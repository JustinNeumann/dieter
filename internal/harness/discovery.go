package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dbpprt/dieter/internal/platform/fault"
)

const (
	// discoveryTTL bounds how long full-catalog discovery results (e.g.
	// `dieter harness list`, GetHarnesses, GetSettingsOptions) are reused
	// without re-spawning provider CLIs (agy, claude, omp/bun, pi, dsh).
	discoveryTTL = 15 * time.Minute
	// discoveryFailureTTL bounds failure backoff for a provider whose discovery
	// failed, preventing retry storms from spawning subprocesses repeatedly.
	discoveryFailureTTL = 2 * time.Minute
	// targetedRefreshCooldown prevents ResolveSelectionWithRefresh from
	// re-spawning a provider CLI on repeated misses right after a successful
	// discovery of that provider.
	targetedRefreshCooldown = 1 * time.Minute
)

var ErrCatalogUnavailable = fault.New(fault.Unavailable, "harness model catalog is temporarily unavailable")

type discoveryResult struct {
	id     string
	models []Model
	err    error
}

type catalogRefreshCall struct {
	done chan struct{}
}

type providerDiscoveryState struct {
	updatedAt   time.Time
	succeededAt time.Time
	failedAt    time.Time
	lastErr     error
	generation  uint64
}

type targetedDiscoveryCall struct {
	done chan struct{}
	err  error
}

func (c *Catalog) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Catalog) discoveryFresh(now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.discovered) > 0 && !c.discoveryUpdated.IsZero() && now.Sub(c.discoveryUpdated) < discoveryTTL
}

// Refresh asks each installed harness for its current model and reasoning
// capabilities, caching results for discoveryTTL and coalescing concurrent
// callers into a single in-flight refresh. The YAML registry remains the
// compatibility and provider-options layer; successfully discovered models are
// what clients see.
func (c *Catalog) Refresh(ctx context.Context) []Adapter {
	if c.static {
		return c.Adapters()
	}
	if c.discoveryFresh(c.currentTime()) {
		return c.Adapters()
	}
	c.refreshMu.Lock()
	if c.discoveryFresh(c.currentTime()) {
		c.refreshMu.Unlock()
		return c.Adapters()
	}
	call := c.refreshInFlight
	if call == nil {
		if ctx.Err() != nil {
			c.refreshMu.Unlock()
			return c.Adapters()
		}
		call = &catalogRefreshCall{done: make(chan struct{})}
		c.refreshInFlight = call
		// Detach the shared refresh from a single caller's RPC timeout so slow
		// providers (such as OMP) finish and populate the cache instead of
		// being killed mid-flight and re-spawned by the next caller. Each
		// provider remains bounded by discoverAdapter's own timeout.
		refreshCtx := context.WithoutCancel(ctx)
		go func() {
			defer func() {
				c.refreshMu.Lock()
				if c.refreshInFlight == call {
					c.refreshInFlight = nil
				}
				close(call.done)
				c.refreshMu.Unlock()
			}()
			c.refreshAll(refreshCtx)
		}()
	}
	c.refreshMu.Unlock()

	select {
	case <-call.done:
	case <-ctx.Done():
	}
	return c.Adapters()
}

// ResolveSelectionWithRefresh validates a selection against the current
// catalog and performs one bounded, provider-only discovery when a dynamic
// model is missing. This closes the gap between a catalog advertised to a
// client and a later create/resume request without weakening strict model
// validation.
func (c *Catalog) ResolveSelectionWithRefresh(ctx context.Context, providerID, modelID string) (Adapter, Model, error) {
	adapter, model, err := c.ResolveSelection(providerID, modelID)
	if err == nil || strings.TrimSpace(modelID) == "" || c.static {
		return adapter, model, err
	}
	providerID = strings.TrimSpace(providerID)
	if _, ok := c.ResolveAdapter(providerID); !ok {
		return adapter, model, err
	}

	refreshErr := c.refreshAdapterOnce(ctx, providerID)
	if refreshErr != nil {
		if ctx.Err() != nil {
			return adapter, model, ctx.Err()
		}
		return adapter, model, fmt.Errorf(
			"%w: could not refresh %q before validating model %q: %w",
			ErrCatalogUnavailable, providerID, strings.TrimSpace(modelID), refreshErr,
		)
	}
	return c.ResolveSelection(providerID, modelID)
}

func (c *Catalog) providerFreshForFullRefresh(providerID string, now time.Time) (skip bool, generation uint64) {
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	state := c.providerState[providerID]
	if state == nil {
		return false, 0
	}
	if !state.succeededAt.IsZero() && now.Sub(state.succeededAt) < discoveryTTL {
		return true, state.generation
	}
	if !state.failedAt.IsZero() && now.Sub(state.failedAt) < discoveryFailureTTL {
		return true, state.generation
	}
	return false, state.generation
}

func (c *Catalog) recordProviderOutcome(providerID string, startGen *uint64, err error) (superseded bool) {
	now := c.currentTime()
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	if c.providerState == nil {
		c.providerState = map[string]*providerDiscoveryState{}
	}
	state := c.providerState[providerID]
	if state == nil {
		state = &providerDiscoveryState{}
		c.providerState[providerID] = state
	}
	if startGen != nil && state.generation != *startGen {
		return true
	}
	state.updatedAt = now
	state.generation++
	if err == nil {
		state.succeededAt = now
		state.failedAt = time.Time{}
		state.lastErr = nil
	} else {
		state.failedAt = now
		state.lastErr = err
	}
	return false
}

func (c *Catalog) refreshAll(ctx context.Context) {
	base := c.configuredSnapshot()
	now := c.currentTime()

	type fullDiscoveryItem struct {
		result   discoveryResult
		startGen uint64
	}
	results := make(chan fullDiscoveryItem, len(base))
	skipped := make(map[string]bool, len(base))
	var wait sync.WaitGroup
	for _, adapter := range base {
		adapter := adapter
		if adapter.ID == "mock" {
			continue
		}
		skip, startGen := c.providerFreshForFullRefresh(adapter.ID, now)
		if skip {
			skipped[adapter.ID] = true
			continue
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			results <- fullDiscoveryItem{
				result:   c.discoverAdapter(ctx, adapter.ID),
				startGen: startGen,
			}
		}()
	}
	wait.Wait()
	close(results)
	byID := make(map[string]fullDiscoveryItem, len(base))
	superseded := make(map[string]bool, len(base))
	for item := range results {
		byID[item.result.id] = item
		gen := item.startGen
		var outcomeErr error
		if item.result.err != nil {
			outcomeErr = item.result.err
		} else if len(item.result.models) == 0 {
			outcomeErr = errors.New("discovery returned no models")
		}
		if c.recordProviderOutcome(item.result.id, &gen, outcomeErr) {
			superseded[item.result.id] = true
		}
	}
	// Snapshot previous state under c.mu.Lock() so a successful provider-only
	// recovery that completed while this full refresh was running cannot be
	// overwritten by a slower result from the full refresh.
	c.mu.Lock()
	previous := catalogByID(c.discovered)
	for index := range base {
		id := base[index].ID
		if skipped[id] || superseded[id] {
			if retained, ok := previous[id]; ok {
				base[index] = cloneAdapter(retained)
			}
			continue
		}
		result := byID[id].result
		if result.err == nil && len(result.models) > 0 {
			base[index] = mergeDiscoveredAdapter(base[index], result.models)
			continue
		}
		if retained, ok := previous[id]; ok {
			base[index] = cloneAdapter(retained)
			slog.Warn("harness model discovery failed; retaining last-known-good catalog", "harness", id, "error", result.err)
		} else if result.err != nil {
			slog.Debug("harness model discovery failed; using configured catalog", "harness", id, "error", result.err)
		}
	}
	c.discovered = base
	c.discoveryUpdated = c.currentTime()
	c.mu.Unlock()
}

func (c *Catalog) refreshAdapterOnce(ctx context.Context, providerID string) error {
	c.providerMu.Lock()
	if state := c.providerState[providerID]; state != nil {
		now := c.currentTime()
		if !state.succeededAt.IsZero() && now.Sub(state.succeededAt) < targetedRefreshCooldown {
			c.providerMu.Unlock()
			return nil
		}
		if !state.failedAt.IsZero() && now.Sub(state.failedAt) < discoveryFailureTTL {
			err := state.lastErr
			c.providerMu.Unlock()
			return err
		}
	}
	c.providerMu.Unlock()

	c.targetedMu.Lock()
	if call := c.targetedCalls[providerID]; call != nil {
		c.targetedMu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if ctx.Err() != nil {
		c.targetedMu.Unlock()
		return ctx.Err()
	}
	call := &targetedDiscoveryCall{done: make(chan struct{})}
	c.targetedCalls[providerID] = call
	c.targetedMu.Unlock()

	refreshCtx := context.WithoutCancel(ctx)
	go func() {
		call.err = c.refreshAdapter(refreshCtx, providerID)
		c.targetedMu.Lock()
		delete(c.targetedCalls, providerID)
		close(call.done)
		c.targetedMu.Unlock()
	}()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Catalog) refreshAdapter(ctx context.Context, providerID string) error {
	base := c.configuredSnapshot()
	var configured Adapter
	found := false
	for _, adapter := range base {
		if adapter.ID == providerID {
			configured, found = adapter, true
			break
		}
	}
	if !found {
		return fmt.Errorf("unsupported harness %q", providerID)
	}
	result := c.discoverAdapter(ctx, providerID)
	c.recordProviderOutcome(providerID, nil, result.err)
	if result.err != nil {
		slog.Warn("targeted harness model discovery failed", "harness", providerID, "error", result.err)
		return result.err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	source := c.discovered
	if len(source) == 0 {
		source = c.configured
	}
	next := make([]Adapter, len(source))
	for index, adapter := range source {
		next[index] = cloneAdapter(adapter)
		if adapter.ID == providerID {
			next[index] = mergeDiscoveredAdapter(configured, result.models)
		}
	}
	c.discovered = next
	return nil
}

func (c *Catalog) discoverAdapter(ctx context.Context, providerID string) discoveryResult {
	// Pi needs two native RPC rounds (models, then per-model levels), and
	// provider CLIs can contend for startup I/O when refreshed together.
	timeout := 30 * time.Second
	// The first ACP-backed discovery prepares the same pinned implementation a
	// turn will use. Subsequent refreshes reuse its content-addressed install.
	if providerID == "omp" || providerID == "dsh" {
		timeout = 10 * time.Minute
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	models, err := c.discoverProvider(commandCtx, providerID)
	if err == nil && len(models) == 0 {
		err = errors.New("discovery returned no models")
	}
	return discoveryResult{id: providerID, models: models, err: err}
}

func (c *Catalog) configuredSnapshot() []Adapter {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]Adapter, len(c.configured))
	for index, adapter := range c.configured {
		result[index] = cloneAdapter(adapter)
	}
	return result
}

func catalogByID(values []Adapter) map[string]Adapter {
	result := make(map[string]Adapter, len(values))
	for _, adapter := range values {
		result[adapter.ID] = adapter
	}
	return result
}

func (c *Catalog) discoverModels(ctx context.Context, provider string) ([]Model, error) {
	switch provider {
	case "codex":
		return c.discoverCodexModels()
	case "claude-code":
		output, err := c.runDiscovery(ctx, "claude", "--help")
		if err != nil {
			return nil, err
		}
		return parseClaudeHelp(output)
	case "pi":
		return c.discoverPiModels(ctx)
	case "omp":
		return c.discoverOMPModels(ctx)
	case "dsh":
		return c.discoverDSHModels(ctx)
	case "antigravity":
		return c.discoverAntigravityModels(ctx)
	default:
		return nil, fmt.Errorf("no discovery integration for %s", provider)
	}
}

type dshDiscoveryDocument struct {
	Models []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		RuntimeModel string `json:"runtimeModel"`
	} `json:"models"`
}

func (c *Catalog) discoverDSHModels(ctx context.Context) ([]Model, error) {
	output, err := c.runDSHDiscovery(ctx)
	if err != nil {
		return nil, err
	}
	var document dshDiscoveryDocument
	if err := json.Unmarshal(output, &document); err != nil {
		return nil, fmt.Errorf("decode DSH ACP model catalog: %w", err)
	}
	models := make([]Model, 0, len(document.Models))
	seen := map[string]bool{}
	for _, item := range document.Models {
		id, name, runtimeModel := strings.TrimSpace(item.ID), strings.TrimSpace(item.Name), strings.TrimSpace(item.RuntimeModel)
		if id == "" || name == "" || runtimeModel == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, Model{ID: id, Name: name, RuntimeModel: &runtimeModel})
	}
	if len(models) == 0 {
		return nil, errors.New("DSH ACP model catalog is empty")
	}
	return models, nil
}

func (c *Catalog) runDSHDiscoveryCommand(ctx context.Context) ([]byte, error) {
	dshHome := strings.TrimSpace(c.env.Value("DSH_HOME"))
	if dshHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dshHome = filepath.Join(home, ".dsh")
	}
	if info, err := os.Stat(dshHome); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("DSH home %q is not initialized", dshHome)
	}

	dieterHome, err := c.discoveryHome()
	if err != nil {
		return nil, err
	}
	runtimeDir, err := NewSubprocessRunner(dieterHome, c.env).ensure(ctx)
	if err != nil {
		return nil, err
	}
	discoveryRoot := filepath.Join(dieterHome, "runtime", "harness", "dsh-discovery")
	command := exec.CommandContext(ctx, discoveryExecutable("node"), filepath.Join(runtimeDir, "dsh-discovery.mjs"), discoveryRoot)
	prepareHarnessCommand(command)
	command.WaitDelay = 9 * time.Second
	command.Dir = runtimeDir
	command.Env = c.env.harnessEnvironment()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("discover DSH ACP models: %s", message)
	}
	return output, nil
}

func mergeDiscoveredAdapter(adapter Adapter, visible []Model) Adapter {
	known := make(map[string]bool, len(visible))
	configured := make(map[string]Model, len(adapter.Models))
	for _, model := range adapter.Models {
		configured[model.ID] = model
	}
	efforts := map[string]bool{}
	for index := range visible {
		model := &visible[index]
		if configuredModel, ok := configured[model.ID]; ok {
			if configuredModel.DefaultEffort != "" && supportsEffort(*model, configuredModel.DefaultEffort) {
				model.DefaultEffort = configuredModel.DefaultEffort
			}
			if model.ContextWindow == 0 && configuredModel.ContextWindow > 0 {
				model.ContextWindow = configuredModel.ContextWindow
			}
		}
		known[model.ID] = true
		for _, effort := range model.Efforts {
			efforts[effort] = true
		}
	}
	for _, model := range adapter.Models {
		if !known[model.ID] {
			model.Hidden = true
			visible = append(visible, model)
		}
	}
	if !known[adapter.DefaultModel] && len(visible) > 0 {
		adapter.DefaultModel = visible[0].ID
	}
	adapter.Models = visible
	if len(efforts) == 0 {
		adapter.Effort = nil
		return adapter
	}
	ids := make([]string, 0, len(efforts))
	for id := range efforts {
		ids = append(ids, id)
	}
	sort.SliceStable(ids, func(i, j int) bool { return effortRank(ids[i]) < effortRank(ids[j]) })
	options := make([]EffortOption, 0, len(ids))
	for _, id := range ids {
		options = append(options, EffortOption{ID: id, Name: effortName(id)})
	}
	label := "Thinking"
	if adapter.ID == "codex" {
		label = "Reasoning"
	} else if adapter.ID == "antigravity" {
		label = "Effort"
	}
	adapter.Effort = &EffortConfig{Label: label, Options: options}
	return adapter
}

func supportsEffort(model Model, effort string) bool {
	for _, supported := range model.Efforts {
		if supported == effort {
			return true
		}
	}
	return false
}

func (c *Catalog) runDiscoveryCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, discoveryExecutable(name), args...)
	command.Env = c.env.discoveryEnvironment()
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	if stdout.Len() > 0 {
		return stdout.Bytes(), err
	}
	return stderr.Bytes(), err
}

// discoveryHome is the DIETER_HOME whose pinned runtimes discovery reuses.
func (c *Catalog) discoveryHome() (string, error) {
	if c.root != "" {
		return c.root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".dieter"), nil
}

func discoveryExecutable(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return name
	}
	for _, directory := range []string{filepath.Join(home, ".bun", "bin"), filepath.Join(home, ".local", "bin")} {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return name
}

func (e Environment) discoveryEnvironment() []string {
	environment := e.environ()
	home, err := os.UserHomeDir()
	if err != nil {
		return environment
	}
	path := e.Value("PATH")
	prefixes := []string{filepath.Join(home, ".bun", "bin"), filepath.Join(home, ".local", "bin")}
	filtered := environment[:0]
	for _, value := range environment {
		if !strings.HasPrefix(value, "PATH=") {
			filtered = append(filtered, value)
		}
	}
	return append(filtered, "PATH="+strings.Join(append(prefixes, path), string(os.PathListSeparator)))
}

type codexCache struct {
	Models []struct {
		Slug                   string `json:"slug"`
		DisplayName            string `json:"display_name"`
		Visibility             string `json:"visibility"`
		SupportedInAPI         bool   `json:"supported_in_api"`
		ContextWindow          int    `json:"context_window"`
		DefaultReasoningLevel  string `json:"default_reasoning_level"`
		SupportedReasoningList []struct {
			Effort string `json:"effort"`
		} `json:"supported_reasoning_levels"`
	} `json:"models"`
}

func (c *Catalog) discoverCodexModels() ([]Model, error) {
	root := strings.TrimSpace(c.env.Value("CODEX_HOME"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(home, ".codex")
	}
	data, err := os.ReadFile(filepath.Join(root, "models_cache.json"))
	if err != nil {
		return nil, err
	}
	var cache codexCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	models := make([]Model, 0, len(cache.Models))
	for _, item := range cache.Models {
		if item.Slug == "" || item.Visibility != "list" {
			continue
		}
		model := Model{ID: item.Slug, Name: item.DisplayName, ContextWindow: item.ContextWindow, DefaultEffort: item.DefaultReasoningLevel}
		for _, level := range item.SupportedReasoningList {
			if level.Effort != "" {
				model.Efforts = append(model.Efforts, level.Effort)
			}
		}
		models = append(models, model)
	}
	return models, nil
}

var (
	claudeEffortPattern = regexp.MustCompile(`(?s)--effort <level>.*?\(([^)]+)\)`)
	claudeAliasPattern  = regexp.MustCompile(`(?s)--model <model>.*?\(e\.g\.\s*(.*?)\)\s*or a`)
	quotedValuePattern  = regexp.MustCompile(`'([^']+)'`)
	agyEffortPattern    = regexp.MustCompile(`--effort\s+.*?\(([a-z|]+)\)`)
	agyModelLinePattern = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)(?:\t+|\s{2,})(.+)$`)
)

func (c *Catalog) discoverAntigravityModels(ctx context.Context) ([]Model, error) {
	modelsOut, err := c.runDiscovery(ctx, "agy", "models")
	if err != nil {
		return nil, err
	}
	models, err := parseAntigravityModels(modelsOut, nil)
	if err != nil {
		return nil, err
	}
	needsHelp := false
	for _, m := range models {
		if !hasFixedAntigravityEffortSuffix(m.ID) {
			needsHelp = true
			break
		}
	}
	if !needsHelp {
		return models, nil
	}
	helpOut, _ := c.runDiscovery(ctx, "agy", "--help")
	if len(helpOut) == 0 {
		return models, nil
	}
	return parseAntigravityModels(modelsOut, helpOut)
}

func hasFixedAntigravityEffortSuffix(id string) bool {
	return strings.HasSuffix(id, "-low") ||
		strings.HasSuffix(id, "-medium") ||
		strings.HasSuffix(id, "-high") ||
		strings.HasSuffix(id, "-xhigh") ||
		strings.HasSuffix(id, "-max")
}

func parseAntigravityModels(modelsData, helpData []byte) ([]Model, error) {
	efforts := []string{"low", "medium", "high", "xhigh", "max"}
	if match := agyEffortPattern.FindStringSubmatch(string(helpData)); len(match) > 1 {
		parsed := []string{}
		for _, value := range strings.Split(match[1], "|") {
			if value = strings.TrimSpace(value); value != "" {
				parsed = append(parsed, value)
			}
		}
		if len(parsed) > 0 {
			efforts = parsed
		}
	}
	models := []Model{}
	seen := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(modelsData))
	for scanner.Scan() {
		line := scanner.Text()
		if cr := strings.LastIndexByte(line, '\r'); cr >= 0 {
			line = line[cr+1:]
		}
		line = strings.TrimSpace(line)
		match := agyModelLinePattern.FindStringSubmatch(line)
		if len(match) != 3 {
			continue
		}
		id, name := strings.TrimSpace(match[1]), strings.TrimSpace(match[2])
		if id == "" || name == "" || seen[id] {
			continue
		}
		seen[id] = true
		model := Model{
			ID:            id,
			Name:          name,
			ContextWindow: antigravityModelContextWindow(id),
		}
		switch {
		case strings.HasSuffix(id, "-low"):
			model.DefaultEffort = "low"
			model.Efforts = []string{"low"}
		case strings.HasSuffix(id, "-medium"):
			model.DefaultEffort = "medium"
			model.Efforts = []string{"medium"}
		case strings.HasSuffix(id, "-xhigh"):
			model.DefaultEffort = "xhigh"
			model.Efforts = []string{"xhigh"}
		case strings.HasSuffix(id, "-high"):
			model.DefaultEffort = "high"
			model.Efforts = []string{"high"}
		case strings.HasSuffix(id, "-max"):
			model.DefaultEffort = "max"
			model.Efforts = []string{"max"}
		default:
			model.Efforts = append([]string(nil), efforts...)
		}
		models = append(models, model)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("agy models returned no models")
	}
	return models, nil
}

func antigravityModelContextWindow(id string) int {
	switch {
	case strings.HasPrefix(id, "gemini-"):
		return 1048576
	case strings.HasPrefix(id, "claude-"):
		return 200000
	case strings.HasPrefix(id, "gpt-oss-"):
		return 131072
	default:
		return 0
	}
}

func parseClaudeHelp(data []byte) ([]Model, error) {
	text := string(data)
	effortMatch := claudeEffortPattern.FindStringSubmatch(text)
	aliasMatch := claudeAliasPattern.FindStringSubmatch(text)
	if len(aliasMatch) < 2 {
		return nil, fmt.Errorf("claude help did not advertise model aliases")
	}
	efforts := []string{}
	if len(effortMatch) > 1 {
		for _, value := range strings.Split(effortMatch[1], ",") {
			if value = strings.TrimSpace(value); value != "" {
				efforts = append(efforts, value)
			}
		}
	}
	models := []Model{}
	for _, match := range quotedValuePattern.FindAllStringSubmatch(aliasMatch[1], -1) {
		id := match[1]
		models = append(models, Model{ID: id, Name: titleWords(id), Efforts: append([]string(nil), efforts...)})
	}
	return models, nil
}

type ompModelEnvelope struct {
	DefaultModel string `json:"defaultModel"`
	Models       []struct {
		Selector      string   `json:"selector"`
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		Provider      string   `json:"provider"`
		ContextWindow int      `json:"contextWindow"`
		Thinking      []string `json:"thinking"`
	} `json:"models"`
}

func parseOMPModels(data []byte) ([]Model, error) {
	var envelope ompModelEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	models := make([]Model, 0, len(envelope.Models))
	for _, item := range envelope.Models {
		id := item.Selector
		if id == "" && item.Provider != "" && item.ID != "" {
			id = item.Provider + "/" + item.ID
		}
		if id == "" {
			continue
		}
		name := item.Name
		if name == "" {
			name = id
		}
		models = append(models, Model{ID: id, Name: name, ContextWindow: item.ContextWindow, Efforts: append([]string(nil), item.Thinking...)})
	}
	configured := strings.TrimSpace(envelope.DefaultModel)
	for index := range models {
		level := ""
		if configured == models[index].ID {
			level = ""
		} else {
			for _, supported := range models[index].Efforts {
				if configured == models[index].ID+":"+supported {
					level = supported
					break
				}
			}
			if level == "" {
				continue
			}
		}
		models[index].DefaultEffort = level
		if index > 0 {
			models[0], models[index] = models[index], models[0]
		}
		break
	}
	return models, nil
}

func (c *Catalog) discoverOMPModels(ctx context.Context) ([]Model, error) {
	output, err := c.runOMPDiscovery(ctx)
	if err != nil {
		return nil, err
	}
	return parseOMPModels(output)
}

func (c *Catalog) runOMPDiscoveryCommand(ctx context.Context) ([]byte, error) {
	dieterHome, err := c.discoveryHome()
	if err != nil {
		return nil, err
	}
	runtimeDir, err := NewSubprocessRunner(dieterHome, c.env).ensure(ctx)
	if err != nil {
		return nil, err
	}
	bunBin, err := ensureManagedBun(ctx, dieterHome, c.env.runtimeArchive())
	if err != nil {
		return nil, fmt.Errorf("prepare managed Bun for pinned OMP discovery: %w", err)
	}
	discoveryRoot := filepath.Join(dieterHome, "runtime", "harness", "omp-discovery")
	command := exec.CommandContext(ctx, discoveryExecutable("node"), filepath.Join(runtimeDir, "omp-discovery.mjs"), discoveryRoot)
	prepareHarnessCommand(command)
	command.WaitDelay = 9 * time.Second
	command.Dir = runtimeDir
	command.Env = c.env.ompHarnessEnvironment(bunBin)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("discover pinned OMP models: %s", message)
	}
	return output, nil
}

type piRPCResponse struct {
	ID      string `json:"id"`
	Success bool   `json:"success"`
	Data    struct {
		Models []struct {
			Provider      string `json:"provider"`
			ID            string `json:"id"`
			Name          string `json:"name"`
			ContextWindow int    `json:"contextWindow"`
		} `json:"models"`
		Levels []string `json:"levels"`
	} `json:"data"`
}

func (c *Catalog) discoverPiModels(ctx context.Context) ([]Model, error) {
	first, err := c.runPiRPC(ctx, []map[string]any{{"id": "models", "type": "get_available_models"}})
	if err != nil {
		return nil, err
	}
	var advertised []struct {
		Provider      string
		ID            string
		Name          string
		ContextWindow int
	}
	for _, response := range first {
		if response.ID == "models" && response.Success {
			for _, item := range response.Data.Models {
				advertised = append(advertised, struct {
					Provider      string
					ID            string
					Name          string
					ContextWindow int
				}{item.Provider, item.ID, item.Name, item.ContextWindow})
			}
		}
	}
	if len(advertised) == 0 {
		return nil, fmt.Errorf("pi returned no models")
	}
	commands := make([]map[string]any, 0, len(advertised)*2)
	for index, item := range advertised {
		commands = append(commands,
			map[string]any{"id": fmt.Sprintf("set-%d", index), "type": "set_model", "provider": item.Provider, "modelId": item.ID},
			map[string]any{"id": fmt.Sprintf("levels-%d", index), "type": "get_available_thinking_levels"},
		)
	}
	responses, err := c.runPiRPC(ctx, commands)
	if err != nil {
		return nil, err
	}
	levels := map[int][]string{}
	for _, response := range responses {
		var index int
		if _, err := fmt.Sscanf(response.ID, "levels-%d", &index); err == nil && response.Success {
			levels[index] = response.Data.Levels
		}
	}
	models := make([]Model, 0, len(advertised))
	for index, item := range advertised {
		id := item.ID
		if item.Provider != "" {
			id = item.Provider + "/" + item.ID
		}
		models = append(models, Model{ID: id, Name: item.Name, ContextWindow: item.ContextWindow, Efforts: levels[index]})
	}
	return models, nil
}

func (c *Catalog) runPiRPC(ctx context.Context, commands []map[string]any) ([]piRPCResponse, error) {
	var input bytes.Buffer
	for _, command := range commands {
		if err := json.NewEncoder(&input).Encode(command); err != nil {
			return nil, err
		}
	}
	command := exec.CommandContext(ctx, discoveryExecutable("pi"), "--mode", "rpc", "--no-session", "--no-tools", "--no-extensions", "--no-skills", "--no-context-files")
	command.Env = c.env.discoveryEnvironment()
	command.Stdin = &input
	output, err := command.Output()
	if err != nil {
		return nil, err
	}
	responses := []piRPCResponse{}
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		var response piRPCResponse
		if json.Unmarshal(scanner.Bytes(), &response) == nil && response.ID != "" {
			responses = append(responses, response)
		}
	}
	return responses, scanner.Err()
}

func effortRank(id string) string {
	order := map[string]string{"off": "00", "minimal": "01", "low": "02", "medium": "03", "high": "04", "xhigh": "05", "max": "06", "ultra": "07", "auto": "08"}
	if rank := order[id]; rank != "" {
		return rank
	}
	return "50-" + id
}

func effortName(id string) string {
	if id == "xhigh" {
		return "Extra high"
	}
	return titleWords(id)
}

func titleWords(value string) string {
	value = strings.ReplaceAll(value, "-", " ")
	return strings.Title(value) //nolint:staticcheck // capability labels are short ASCII identifiers
}
