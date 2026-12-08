package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// discoveryTestCatalog is an isolated catalog with one dynamic provider whose
// discovery is replaced by discover.
func discoveryTestCatalog(t *testing.T, discover func(context.Context, string) ([]Model, error)) *Catalog {
	t.Helper()
	catalog := StaticCatalog(false)
	catalog.static = false
	catalog.configured = []Adapter{{
		ID: "dynamic", Name: "Dynamic", Runtime: "dynamic", DefaultModel: "default",
		Models: []Model{{ID: "default", Name: "Configured default"}},
	}}
	catalog.source = "test"
	catalog.discoverProvider = discover
	return catalog
}

func (c *Catalog) expireDiscoveryCache() {
	c.mu.Lock()
	c.discoveryUpdated = time.Time{}
	c.mu.Unlock()
	c.providerMu.Lock()
	clear(c.providerState)
	c.providerMu.Unlock()
}

func TestRefreshCatalogRetainsLastKnownGoodProviderModels(t *testing.T) {
	calls := 0
	catalog := discoveryTestCatalog(t, func(context.Context, string) ([]Model, error) {
		calls++
		if calls == 1 {
			return []Model{{ID: "dynamic/model", Name: "Dynamic model", Efforts: []string{"high"}}}, nil
		}
		return nil, errors.New("provider temporarily unavailable")
	})

	catalog.Refresh(context.Background())
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("initial dynamic selection: %v", err)
	}
	catalog.expireDiscoveryCache()
	catalog.Refresh(context.Background())
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("selection after failed refresh: %v", err)
	}
	if calls != 2 {
		t.Fatalf("discovery calls=%d, want 2", calls)
	}
}

func TestResolveSelectionWithRefreshRecoversDynamicMiss(t *testing.T) {
	calls := 0
	catalog := discoveryTestCatalog(t, func(_ context.Context, provider string) ([]Model, error) {
		calls++
		if provider != "dynamic" {
			t.Fatalf("provider=%q", provider)
		}
		return []Model{{ID: "dynamic/model", Name: "Dynamic model", DefaultEffort: "high", Efforts: []string{"high"}}}, nil
	})

	adapter, model, err := catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/model")
	if err != nil {
		t.Fatal(err)
	}
	if adapter.ID != "dynamic" || adapter.DefaultModel != "dynamic/model" || model.ID != "dynamic/model" {
		t.Fatalf("adapter=%#v model=%#v", adapter, model)
	}
	if calls != 1 {
		t.Fatalf("discovery calls=%d, want 1", calls)
	}
}

func TestResolveSelectionWithRefreshReportsDiscoveryFailureAsTemporary(t *testing.T) {
	catalog := discoveryTestCatalog(t, func(context.Context, string) ([]Model, error) {
		return nil, errors.New("provider is starting")
	})

	_, _, err := catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/model")
	if !errors.Is(err, ErrCatalogUnavailable) {
		t.Fatalf("error=%v, want ErrCatalogUnavailable", err)
	}
}

func TestRefreshCatalogPublishesAtomicallyAcrossFailure(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	catalog := discoveryTestCatalog(t, func(context.Context, string) ([]Model, error) {
		calls++
		if calls == 1 {
			return []Model{{ID: "dynamic/model", Name: "Dynamic model"}}, nil
		}
		close(started)
		<-release
		return nil, errors.New("provider temporarily unavailable")
	})

	catalog.Refresh(context.Background())
	catalog.expireDiscoveryCache()
	done := make(chan struct{})
	go func() {
		catalog.Refresh(context.Background())
		close(done)
	}()
	<-started
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("selection during refresh: %v", err)
	}
	close(release)
	<-done
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("selection after failed refresh: %v", err)
	}
}

func TestTargetedRefreshDoesNotWaitForStalledFullCatalogRefresh(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	catalog := discoveryTestCatalog(t, func(context.Context, string) ([]Model, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return nil, errors.New("full refresh stalled and failed")
		}
		return []Model{{ID: "dynamic/model", Name: "Dynamic model"}}, nil
	})

	done := make(chan struct{})
	go func() {
		catalog.Refresh(context.Background())
		close(done)
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_, model, resolveErr := catalog.ResolveSelectionWithRefresh(ctx, "dynamic", "dynamic/model")
	cancel()
	close(release)
	<-done

	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	if model.ID != "dynamic/model" {
		t.Fatalf("model=%#v", model)
	}
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("full refresh overwrote targeted recovery: %v", err)
	}
}

func TestLiveProviderDiscovery(t *testing.T) {
	if os.Getenv("DIETER_TEST_LIVE_DISCOVERY") != "1" {
		t.Skip("set DIETER_TEST_LIVE_DISCOVERY=1 to query installed provider integrations")
	}
	catalog := DefaultCatalog(t.TempDir(), false)
	for _, provider := range []string{"codex", "claude-code", "pi", "omp", "dsh"} {
		t.Run(provider, func(t *testing.T) {
			timeout := 45 * time.Second
			if provider == "omp" {
				timeout = 4 * time.Minute
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			models, err := catalog.discoverModels(ctx, provider)
			if err != nil {
				t.Fatal(err)
			}
			if len(models) == 0 {
				t.Fatal("integration returned no models")
			}
			for _, model := range models {
				if model.ID == "default" {
					t.Fatal("integration exposed a synthetic default model")
				}
			}
			if provider == "omp" {
				want := []string{
					"openai-codex/gpt-6-luna",
					"openai-codex/gpt-6-sol",
					"openai-codex/gpt-6-astra",
				}
				if len(models) != len(want) {
					t.Fatalf("OMP models=%#v, want %v", models, want)
				}
				for index := range want {
					if models[index].ID != want[index] {
						t.Fatalf("OMP model %d=%q, want %q", index, models[index].ID, want[index])
					}
				}
			}
		})
	}
}

func TestDiscoverCodexModelsIncludesVisibleGPT61(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	cache := `{
  "models": [
    {
      "slug": "gpt-6.1-sol",
      "display_name": "GPT-6.1-Sol",
      "visibility": "list",
      "supported_in_api": true,
      "context_window": 272000,
      "default_reasoning_level": "low",
      "supported_reasoning_levels": [
        {"effort": "low"}, {"effort": "medium"}, {"effort": "high"},
        {"effort": "xhigh"}, {"effort": "max"}, {"effort": "ultra"}
      ]
    },
    {
      "slug": "gpt-6-astra",
      "display_name": "GPT-6-Astra",
      "visibility": "list",
      "supported_in_api": true,
      "context_window": 272000,
      "default_reasoning_level": "medium",
      "supported_reasoning_levels": [
        {"effort": "low"},
        {"effort": "medium"},
        {"effort": "high"},
        {"effort": "xhigh"},
        {"effort": "max"},
        {"effort": "ultra"}
      ]
    },
    {
      "slug": "internal-only",
      "display_name": "Internal only",
      "visibility": "hide",
      "context_window": 1
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(root, "models_cache.json"), []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}

	models, err := StaticCatalog(false).discoverCodexModels()
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("models=%#v, want visible Sol and Astra", models)
	}
	sol := models[0]
	if sol.ID != "gpt-6.1-sol" || sol.Name != "GPT-6.1-Sol" || sol.DefaultEffort != "low" {
		t.Fatalf("Sol=%#v", sol)
	}
	astra := models[1]
	if astra.ID != "gpt-6-astra" || astra.Name != "GPT-6-Astra" || astra.ContextWindow != 272000 || astra.DefaultEffort != "medium" {
		t.Fatalf("Astra=%#v", astra)
	}
	if got, want := strings.Join(astra.Efforts, ","), "low,medium,high,xhigh,max,ultra"; got != want {
		t.Fatalf("Astra efforts=%q want %q", got, want)
	}
}

func TestDiscoverDSHModelsPreservesOpaqueACPSelectors(t *testing.T) {
	catalog := StaticCatalog(false)
	catalog.runDSHDiscovery = func(context.Context) ([]byte, error) {
		return []byte(`{"models":[{"id":"local/fast","name":"Fast · Local","runtimeModel":"[\"local\",\"fast\"]"}]}`), nil
	}
	models, err := catalog.discoverModels(context.Background(), "dsh")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "local/fast" || models[0].RuntimeModel == nil || *models[0].RuntimeModel != `["local","fast"]` {
		t.Fatalf("unexpected DSH models: %#v", models)
	}
}

func TestDiscoverDSHModelsRejectsInvalidCatalog(t *testing.T) {
	catalog := StaticCatalog(false)
	catalog.runDSHDiscovery = func(context.Context) ([]byte, error) {
		return []byte(`{"models":[{"id":"","name":"Broken","runtimeModel":""}]}`), nil
	}
	if _, err := catalog.discoverModels(context.Background(), "dsh"); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseOMPModelsUsesIntegrationSelectorsAndThinking(t *testing.T) {
	models, err := parseOMPModels([]byte(`{"models":[{"provider":"local","id":"deepseek","selector":"local/deepseek","name":"DeepSeek","contextWindow":1048576,"thinking":["high","max"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "local/deepseek" || models[0].ContextWindow != 1048576 {
		t.Fatalf("unexpected models: %#v", models)
	}
	if got := models[0].Efforts; len(got) != 2 || got[0] != "high" || got[1] != "max" {
		t.Fatalf("unexpected thinking levels: %#v", got)
	}
}

func TestDiscoverOMPModelsUsesPinnedCatalog(t *testing.T) {
	catalog := StaticCatalog(false)
	catalog.runOMPDiscovery = func(context.Context) ([]byte, error) {
		return []byte(`{"models":[{"selector":"openrouter/openai/gpt-6-sol","name":"GPT-6 Sol","thinking":["max"]}]}`), nil
	}
	models, err := catalog.discoverModels(context.Background(), "omp")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "openrouter/openai/gpt-6-sol" {
		t.Fatalf("unexpected pinned OMP models: %#v", models)
	}
}

func TestParseOMPModelsSelectsTheExactConfiguredModelAndEffort(t *testing.T) {
	models, err := parseOMPModels([]byte(`{"defaultModel":"openrouter/model:free:high","models":[{"selector":"openrouter/model","name":"Base","thinking":["high"]},{"selector":"openrouter/model:free","name":"Free","thinking":["low","high"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "openrouter/model:free" || models[0].DefaultEffort != "high" {
		t.Fatalf("unexpected configured OMP model: %#v", models)
	}
}

func TestParseClaudeHelpUsesAdvertisedAliasesAndEfforts(t *testing.T) {
	models, err := parseClaudeHelp([]byte(`
  --effort <level> Effort level for the current session
                   (low, medium, high, xhigh, max)
  --model <model>  Model for the current session. Provide an alias for the
                   latest model (e.g. 'fable', 'opus', or 'sonnet') or a
                   model's full name (e.g. 'claude-fable-5').
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 3 || models[0].ID != "fable" || len(models[0].Efforts) != 5 || models[0].Efforts[4] != "max" {
		t.Fatalf("unexpected models: %#v", models)
	}
}

func TestParseAntigravityModelsStripsSpinnerAndExtractsLevelsAndWindows(t *testing.T) {
	modelsOut := []byte("\r⠋ Fetching available models...\r⠙ Fetching available models...\rgemini-3.8-flash-high     Gemini 3.8 Flash (High)\nclaude-opus-5-5-low       Claude Opus 5.5 (Low)\ngpt-oss-120b-medium       GPT-OSS 120B (Medium)\ngemini-4-argon            Gemini 4 Argon\n")
	helpOut := []byte("  --effort  Reasoning effort for the current CLI session (low|medium|high|xhigh|max)\n")
	models, err := parseAntigravityModels(modelsOut, helpOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 4 {
		t.Fatalf("unexpected models count: %#v", models)
	}
	if models[0].ID != "gemini-3.8-flash-high" || models[0].Name != "Gemini 3.8 Flash (High)" || models[0].ContextWindow != 1048576 || models[0].DefaultEffort != "high" || strings.Join(models[0].Efforts, ",") != "high" {
		t.Fatalf("unexpected gemini flash model: %#v", models[0])
	}
	if models[1].ID != "claude-opus-5-5-low" || models[1].ContextWindow != 200000 || models[1].DefaultEffort != "low" || strings.Join(models[1].Efforts, ",") != "low" {
		t.Fatalf("unexpected claude model: %#v", models[1])
	}
	if models[2].ID != "gpt-oss-120b-medium" || models[2].ContextWindow != 131072 || models[2].DefaultEffort != "medium" || strings.Join(models[2].Efforts, ",") != "medium" {
		t.Fatalf("unexpected gpt-oss model: %#v", models[2])
	}
	if models[3].ID != "gemini-4-argon" || models[3].ContextWindow != 1048576 || models[3].DefaultEffort != "" || strings.Join(models[3].Efforts, ",") != "low,medium,high,xhigh,max" {
		t.Fatalf("unexpected base gemini model: %#v", models[3])
	}
}

func TestMergeDiscoveredCatalogHidesCompatibilityModels(t *testing.T) {
	adapter := Adapter{ID: "pi", DefaultModel: "default", Models: []Model{{ID: "default"}, {ID: "old"}}}
	merged := mergeDiscoveredAdapter(adapter, []Model{{ID: "local/current", Efforts: []string{"low"}}})
	if merged.DefaultModel != "local/current" || len(merged.Models) != 3 || merged.Models[1].Hidden != true {
		t.Fatalf("unexpected merged adapter: %#v", merged)
	}
	if merged.Effort == nil || len(merged.Effort.Options) != 1 || merged.Effort.Options[0].ID != "low" {
		t.Fatalf("unexpected effort catalog: %#v", merged.Effort)
	}
}

func TestMergeDiscoveredCatalogPrefersSupportedConfiguredDefaultEffort(t *testing.T) {
	adapter := Adapter{ID: "codex", DefaultModel: "sol", Models: []Model{{ID: "sol", DefaultEffort: "xhigh"}}}
	merged := mergeDiscoveredAdapter(adapter, []Model{
		{ID: "sol", DefaultEffort: "low", Efforts: []string{"low", "high", "xhigh"}},
		{ID: "spark", DefaultEffort: "high", Efforts: []string{"low", "high"}},
	})
	if got := merged.Models[0].DefaultEffort; got != "xhigh" {
		t.Fatalf("configured default effort=%q want xhigh", got)
	}
	if got := merged.Models[1].DefaultEffort; got != "high" {
		t.Fatalf("discovered default effort=%q want high", got)
	}
}

func TestMergeDiscoveredCatalogKeepsProviderDefaultWhenConfiguredValueIsUnsupported(t *testing.T) {
	adapter := Adapter{ID: "codex", DefaultModel: "sol", Models: []Model{{ID: "sol", DefaultEffort: "xhigh"}}}
	merged := mergeDiscoveredAdapter(adapter, []Model{{ID: "sol", DefaultEffort: "low", Efforts: []string{"low", "high"}}})
	if got := merged.Models[0].DefaultEffort; got != "low" {
		t.Fatalf("unsupported configured default replaced provider default with %q", got)
	}
}

func TestMergeDiscoveredCatalogSurvivesAnEmptyDiscovery(t *testing.T) {
	adapter := Adapter{ID: "pi", DefaultModel: "default"}
	merged := mergeDiscoveredAdapter(adapter, nil)
	if merged.DefaultModel != "default" || len(merged.Models) != 0 || merged.Effort != nil {
		t.Fatalf("unexpected merged adapter: %#v", merged)
	}
}

func TestParseAntigravityModelsHandlesSingleTabAndAllEffortSuffixes(t *testing.T) {
	// Non-TTY `agy models` prints `<id>\t<name>` with a single tab delimiter.
	modelsOut := []byte(
		"gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\n" +
			"claude-opus-5-5-max\tClaude Opus 5.5 (Max)\n" +
			"gemini-3.8-flash-high\tGemini 3.8 Flash (High)\n" +
			"gemini-4-argon\tGemini 4 Argon\n",
	)
	helpOut := []byte("  --effort  Reasoning effort (low|medium|high|xhigh|max)\n")
	models, err := parseAntigravityModels(modelsOut, helpOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 4 {
		t.Fatalf("models count=%d, want 4: %#v", len(models), models)
	}
	if models[0].ID != "gemini-4-neon-xhigh" || models[0].DefaultEffort != "xhigh" || strings.Join(models[0].Efforts, ",") != "xhigh" {
		t.Fatalf("unexpected xhigh model: %#v", models[0])
	}
	if models[1].ID != "claude-opus-5-5-max" || models[1].DefaultEffort != "max" || strings.Join(models[1].Efforts, ",") != "max" {
		t.Fatalf("unexpected max model: %#v", models[1])
	}
	if models[2].ID != "gemini-3.8-flash-high" || models[2].DefaultEffort != "high" || strings.Join(models[2].Efforts, ",") != "high" {
		t.Fatalf("unexpected high model: %#v", models[2])
	}
	if models[3].ID != "gemini-4-argon" || models[3].DefaultEffort != "" || strings.Join(models[3].Efforts, ",") != "low,medium,high,xhigh,max" {
		t.Fatalf("unexpected base model: %#v", models[3])
	}
}

func TestDiscoverAntigravityModelsSkipsHelpWhenAllModelsHaveFixedSuffixes(t *testing.T) {
	catalog := StaticCatalog(false)
	var commands []string
	catalog.runDiscovery = func(_ context.Context, name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		if name == "agy" && len(args) == 1 && args[0] == "models" {
			return []byte("gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"), nil
		}
		t.Fatalf("unexpected command: %s %v", name, args)
		return nil, nil
	}
	models, err := catalog.discoverAntigravityModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || len(commands) != 1 || commands[0] != "agy models" {
		t.Fatalf("models=%#v commands=%v", models, commands)
	}

	// When a model lacks a fixed effort suffix, `agy --help` is consulted once.
	commands = nil
	catalog.runDiscovery = func(_ context.Context, name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		if len(args) == 1 && args[0] == "models" {
			return []byte("gemini-4-argon\tGemini 4 Argon\n"), nil
		}
		return []byte("  --effort  Effort level (low|high|max)\n"), nil
	}
	models, err = catalog.discoverAntigravityModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 2 || commands[1] != "agy --help" || strings.Join(models[0].Efforts, ",") != "low,high,max" {
		t.Fatalf("models=%#v commands=%v", models, commands)
	}
}

func TestRefreshCatalogCachesResultsAndDeduplicatesConcurrentCallers(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	catalog := discoveryTestCatalog(t, func(ctx context.Context, _ string) ([]Model, error) {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []Model{{ID: "dynamic/model", Name: "Dynamic model"}}, nil
	})
	catalog.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}

	// Cancel the first caller mid-flight; the shared refresh must continue and
	// populate the cache for concurrent and subsequent callers.
	shortCtx, cancelShort := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		catalog.Refresh(shortCtx)
	}()
	<-started
	go func() {
		defer wg.Done()
		catalog.Refresh(context.Background())
	}()
	go func() {
		defer wg.Done()
		catalog.Refresh(context.Background())
	}()
	cancelShort()
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("concurrent Refresh calls triggered %d discoveries, want 1", calls.Load())
	}

	// Repeated calls within discoveryTTL must hit the cache.
	mu.Lock()
	clock = clock.Add(discoveryTTL - time.Second)
	mu.Unlock()
	for range 5 {
		catalog.Refresh(context.Background())
	}
	if calls.Load() != 1 {
		t.Fatalf("cached Refresh calls triggered %d discoveries, want 1", calls.Load())
	}
	if _, _, err := catalog.ResolveSelection("dynamic", "dynamic/model"); err != nil {
		t.Fatalf("cached model missing after canceled first caller: %v", err)
	}

	// Advancing past discoveryTTL refreshes once.
	mu.Lock()
	clock = clock.Add(2 * time.Second)
	mu.Unlock()
	catalog.Refresh(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("expired Refresh triggered %d discoveries, want 2", calls.Load())
	}
}

func TestResolveSelectionWithRefreshCooldownAndFailureBackoff(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	fail := true

	catalog := discoveryTestCatalog(t, func(context.Context, string) ([]Model, error) {
		calls.Add(1)
		mu.Lock()
		shouldFail := fail
		mu.Unlock()
		if shouldFail {
			return nil, errors.New("cli failed")
		}
		return []Model{{ID: "dynamic/model", Name: "Dynamic model"}}, nil
	})
	catalog.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}

	// Repeated failures within discoveryFailureTTL must not re-spawn subprocesses.
	for range 5 {
		_, _, err := catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/model")
		if !errors.Is(err, ErrCatalogUnavailable) {
			t.Fatalf("err=%v, want ErrCatalogUnavailable", err)
		}
		mu.Lock()
		clock = clock.Add(16 * time.Second)
		mu.Unlock()
	}
	if calls.Load() != 1 {
		t.Fatalf("failure retry storm ran %d discoveries within backoff, want 1", calls.Load())
	}

	// Once failure backoff expires, discovery retries and recovers.
	mu.Lock()
	fail = false
	clock = clock.Add(discoveryFailureTTL)
	mu.Unlock()
	_, model, err := catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/model")
	if err != nil || model.ID != "dynamic/model" {
		t.Fatalf("recovery failed: model=%#v err=%v", model, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}

	// A full Refresh right after targeted discovery must skip the fresh provider.
	catalog.Refresh(context.Background())
	if calls.Load() != 2 {
		t.Fatalf("full Refresh re-discovered fresh provider: calls=%d, want 2", calls.Load())
	}

	// Repeated misses for an unknown model within targetedRefreshCooldown must
	// not re-spawn discovery.
	for range 4 {
		_, _, err = catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/does-not-exist")
		if err == nil {
			t.Fatal("expected unknown model error")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("unknown model miss bypassed cooldown: calls=%d, want 2", calls.Load())
	}

	// After targetedRefreshCooldown expires, targeted refresh tries again.
	mu.Lock()
	clock = clock.Add(targetedRefreshCooldown + time.Second)
	mu.Unlock()
	_, _, _ = catalog.ResolveSelectionWithRefresh(context.Background(), "dynamic", "dynamic/does-not-exist")
	if calls.Load() != 3 {
		t.Fatalf("calls after cooldown=%d, want 3", calls.Load())
	}
}
