package kanban

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/replication/crdt"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/replica"
)

const maxLocalCardCacheEntries = 4096

type dirStamp struct {
	exists  bool
	modNano int64
	size    int64
}

func statDir(path string) dirStamp {
	info, err := os.Stat(path)
	if err != nil {
		return dirStamp{}
	}
	return dirStamp{exists: true, modNano: info.ModTime().UnixNano(), size: info.Size()}
}

func sameFileInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

type localCardCacheEntry struct {
	info os.FileInfo
	card model.Card
	used uint64
}

type localCardCache struct {
	mu      sync.Mutex
	clock   uint64
	entries map[string]localCardCacheEntry
}

type localCheckoutCacheEntry struct {
	info     os.FileInfo
	checkout model.Checkout
}

type localCheckoutCache struct {
	mu      sync.Mutex
	entries map[string]localCheckoutCacheEntry
}

type archivedMergeCache struct {
	mu     sync.Mutex
	loaded bool
	stamp  dirStamp
	cards  []model.Card
}

type directoryRevision struct {
	metadata      home.Revision
	replica       replica.Revision
	localWriteSeq uint64
	cardDir       dirStamp
	workspaceDir  dirStamp
	prDir         dirStamp
	checkoutDir   dirStamp
}

// directorySnapshot holds an immutable in-memory projection of all projects,
// boards, and active (non-archived) cards/chats for a single store revision.
// Callers always receive cloned values so mutations cannot alias the cache.
type directorySnapshot struct {
	revision directoryRevision

	projectRedirects map[string]string
	allProjects      []model.Project
	activeProjects   []model.Project
	archivedProjects []model.Project
	activeProjectSet map[string]bool

	allBoards       []model.Board
	activeBoards    []model.Board
	boardsByProject map[string][]model.Board

	activeCards          []model.Card
	activeCardsByProject map[string][]model.Card
	activeChatsByProject map[string][]model.Card

	autoArchiveDelays map[string]time.Duration
}

func (snap *directorySnapshot) canonicalProjectRef(ref string) string {
	if target, ok := snap.projectRedirects[ref]; ok {
		return target
	}
	return ref
}

func (s *Store) currentDirectoryRevision() (directoryRevision, error) {
	metadata, err := s.home.MetadataRevision()
	if err != nil {
		return directoryRevision{}, err
	}
	repRev, err := s.replica.CurrentRevision()
	if err != nil {
		return directoryRevision{}, err
	}
	return directoryRevision{
		metadata:      metadata,
		replica:       repRev,
		localWriteSeq: s.localWriteSeq.Load(),
		cardDir:       statDir(s.home.CardDir()),
		workspaceDir:  statDir(s.home.WorkspaceDir()),
		prDir:         statDir(s.home.PullRequestDir()),
		checkoutDir:   statDir(filepath.Join(s.home.Root, "checkouts")),
	}, nil
}

func (s *Store) noteLocalWrite() {
	s.localWriteSeq.Add(1)
}

func (s *Store) loadDirectory(ctx context.Context) (*directorySnapshot, error) {
	if s.home.SyncMutationPending() {
		return s.buildDirectorySnapshot(ctx, directoryRevision{})
	}
	rev, err := s.currentDirectoryRevision()
	if err != nil {
		return nil, err
	}
	s.dirMu.RLock()
	if s.dirSnap != nil && s.dirSnap.revision == rev {
		snap := s.dirSnap
		s.dirMu.RUnlock()
		return snap, nil
	}
	s.dirMu.RUnlock()

	// Coalesce concurrent cold builds (such as parallel status/project/card
	// polls) so only one goroutine materializes the snapshot.
	s.dirBuildMu.Lock()
	defer s.dirBuildMu.Unlock()

	if s.home.SyncMutationPending() {
		return s.buildDirectorySnapshot(ctx, directoryRevision{})
	}
	rev, err = s.currentDirectoryRevision()
	if err != nil {
		return nil, err
	}
	s.dirMu.RLock()
	if s.dirSnap != nil && s.dirSnap.revision == rev {
		snap := s.dirSnap
		s.dirMu.RUnlock()
		return snap, nil
	}
	s.dirMu.RUnlock()

	snap, err := s.buildDirectorySnapshot(ctx, rev)
	if err != nil {
		return nil, err
	}
	if ctx.Err() == nil && !s.home.SyncMutationPending() {
		if after, afterErr := s.currentDirectoryRevision(); afterErr == nil && after == rev {
			s.dirMu.Lock()
			s.dirSnap = snap
			s.dirMu.Unlock()
		}
	}
	return snap, nil
}

func (s *Store) buildDirectorySnapshot(ctx context.Context, rev directoryRevision) (*directorySnapshot, error) {
	_, data, err := s.replica.ListSnapshot()
	defer data.Close()
	if err != nil {
		return nil, err
	}

	projects, redirects, err := s.projectsFrom(data)
	if err != nil {
		return nil, err
	}
	boards, err := s.boardsFrom(data)
	if err != nil {
		return nil, err
	}
	cards, err := s.activeCardsFrom(ctx, data)
	if err != nil {
		return nil, err
	}

	activeBoards := make([]model.Board, 0, len(boards))
	boardsByProject := make(map[string][]model.Board, len(projects))
	for _, board := range boards {
		if !board.Retired {
			activeBoards = append(activeBoards, board)
			boardsByProject[board.ProjectID] = append(boardsByProject[board.ProjectID], board)
		}
	}

	cardsByProject := make(map[string][]model.Card, len(projects))
	chatsByProject := make(map[string][]model.Card, len(projects))
	for _, card := range cards {
		if card.Archived {
			continue
		}
		if card.Scope == model.ConversationScopeChat {
			chatsByProject[card.ProjectID] = append(chatsByProject[card.ProjectID], card)
		} else {
			cardsByProject[card.ProjectID] = append(cardsByProject[card.ProjectID], card)
		}
	}
	sortProjectCards := func(items []model.Card) {
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].Lane != items[j].Lane {
				return items[i].Lane < items[j].Lane
			}
			return items[i].Position < items[j].Position
		})
	}
	for projectID := range cardsByProject {
		sortProjectCards(cardsByProject[projectID])
	}
	for projectID := range chatsByProject {
		sortProjectCards(chatsByProject[projectID])
	}

	activeProjects := make([]model.Project, 0, len(projects))
	archivedProjects := make([]model.Project, 0)
	activeProjectSet := make(map[string]bool, len(projects))
	for i := range projects {
		id := projects[i].ID
		projects[i].BoardCount = len(boardsByProject[id])
		projects[i].CardCount = len(cardsByProject[id])
		projects[i].ChatCount = len(chatsByProject[id])
		if projects[i].Archived {
			archivedProjects = append(archivedProjects, projects[i])
		} else {
			activeProjects = append(activeProjects, projects[i])
			activeProjectSet[id] = true
		}
	}

	delays := map[string]time.Duration{}
	for _, board := range activeBoards {
		if delay, enabled := doneArchiveDelay(board.DoneArchivePolicy); enabled && activeProjectSet[board.ProjectID] {
			delays[board.ID] = delay
		}
	}

	return &directorySnapshot{
		revision:             rev,
		projectRedirects:     redirects,
		allProjects:          projects,
		activeProjects:       activeProjects,
		archivedProjects:     archivedProjects,
		activeProjectSet:     activeProjectSet,
		allBoards:            boards,
		activeBoards:         activeBoards,
		boardsByProject:      boardsByProject,
		activeCards:          cards,
		activeCardsByProject: cardsByProject,
		activeChatsByProject: chatsByProject,
		autoArchiveDelays:    delays,
	}, nil
}

func (s *Store) readLocalCardRaw(path string) (model.Card, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		s.localCards.mu.Lock()
		delete(s.localCards.entries, path)
		s.localCards.mu.Unlock()
		return model.Card{}, home.ErrNotFound
	}
	if err != nil {
		return model.Card{}, err
	}
	s.localCards.mu.Lock()
	if entry, ok := s.localCards.entries[path]; ok && sameFileInfo(entry.info, info) {
		s.localCards.clock++
		entry.used = s.localCards.clock
		s.localCards.entries[path] = entry
		card := cloneCard(entry.card)
		s.localCards.mu.Unlock()
		return card, nil
	}
	s.localCards.mu.Unlock()

	var item model.Card
	body, readErr := home.ReadMarkdown(path, &item)
	if readErr != nil {
		return model.Card{}, readErr
	}
	item.InitialPrompt = body
	if item.Scope == "" {
		if item.BoardID == "" {
			item.Scope = model.ConversationScopeChat
		} else {
			item.Scope = model.ConversationScopeBoard
		}
	}
	item.WorkspaceMode, readErr = NormalizeWorkspaceMode(item.WorkspaceMode)
	if readErr != nil {
		return model.Card{}, readErr
	}
	if after, statErr := os.Stat(path); statErr == nil && sameFileInfo(info, after) {
		s.localCards.mu.Lock()
		if s.localCards.entries == nil {
			s.localCards.entries = make(map[string]localCardCacheEntry)
		}
		if _, exists := s.localCards.entries[path]; !exists && len(s.localCards.entries) >= maxLocalCardCacheEntries {
			oldest := ""
			age := ^uint64(0)
			for key, entry := range s.localCards.entries {
				if entry.used < age {
					oldest, age = key, entry.used
				}
			}
			delete(s.localCards.entries, oldest)
		}
		s.localCards.clock++
		s.localCards.entries[path] = localCardCacheEntry{info: info, card: cloneCard(item), used: s.localCards.clock}
		s.localCards.mu.Unlock()
	}
	return item, nil
}

func (s *Store) readLocalCheckout(id string) (model.Checkout, bool) {
	path := filepath.Join(s.home.Root, "checkouts", id+".json")
	info, err := os.Stat(path)
	if err != nil {
		s.localCheckouts.mu.Lock()
		delete(s.localCheckouts.entries, id)
		s.localCheckouts.mu.Unlock()
		return model.Checkout{}, false
	}
	s.localCheckouts.mu.Lock()
	if entry, ok := s.localCheckouts.entries[id]; ok && sameFileInfo(entry.info, info) {
		c := cloneCheckout(entry.checkout)
		s.localCheckouts.mu.Unlock()
		return c, true
	}
	s.localCheckouts.mu.Unlock()

	var local model.Checkout
	if err := home.ReadJSON(path, &local); err != nil {
		return model.Checkout{}, false
	}
	if after, statErr := os.Stat(path); statErr == nil && sameFileInfo(info, after) {
		s.localCheckouts.mu.Lock()
		if s.localCheckouts.entries == nil {
			s.localCheckouts.entries = make(map[string]localCheckoutCacheEntry)
		}
		s.localCheckouts.entries[id] = localCheckoutCacheEntry{info: info, checkout: cloneCheckout(local)}
		s.localCheckouts.mu.Unlock()
	}
	return local, true
}

// LocalMergedCards returns local cards owned by this daemon in active projects
// that carry MergedIntoCardID, without invoking workspace/PR/token-usage hooks
// or re-scanning archived cards when the archive directory has not changed.
func (s *Store) LocalMergedCards() ([]model.Card, error) {
	identity, err := s.replica.PeerIdentity()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	paths, err := home.ListMarkdown(s.home.CardDir())
	if err != nil {
		return nil, err
	}
	var candidates []model.Card
	for _, path := range paths {
		card, readErr := s.readLocalCardRaw(path)
		if errors.Is(readErr, home.ErrNotFound) || errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return nil, readErr
		}
		if card.MergedIntoCardID != "" {
			candidates = append(candidates, card)
		}
	}
	archivedCards, err := s.archivedLocalMergedCards()
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, archivedCards...)
	if len(candidates) == 0 {
		return nil, nil
	}
	snap, err := s.loadDirectory(context.Background())
	if err != nil {
		return nil, err
	}
	_, data, err := s.replica.ListSnapshot()
	defer data.Close()
	if err != nil {
		return nil, err
	}
	merged := make([]model.Card, 0, len(candidates))
	for _, local := range candidates {
		item, ok, sharedErr := SharedCard(data, local.ID, local)
		if sharedErr != nil {
			return nil, sharedErr
		}
		if !ok || item.OwnerDaemonID != identity.DaemonID || item.MergedIntoCardID == "" {
			continue
		}
		if !snap.activeProjectSet[item.ProjectID] {
			continue
		}
		merged = append(merged, item)
	}
	return merged, data.Err()
}

func (s *Store) archivedLocalMergedCards() ([]model.Card, error) {
	dir := s.home.ArchivedCardDir()
	stamp := statDir(dir)
	if !stamp.exists {
		return nil, nil
	}
	s.archivedMerges.mu.Lock()
	if s.archivedMerges.loaded && s.archivedMerges.stamp == stamp {
		cached := cloneCards(s.archivedMerges.cards)
		s.archivedMerges.mu.Unlock()
		return cached, nil
	}
	s.archivedMerges.mu.Unlock()

	paths, err := home.ListMarkdown(dir)
	if err != nil {
		return nil, err
	}
	var allMerged []model.Card
	for _, path := range paths {
		card, readErr := s.readLocalCardRaw(path)
		if errors.Is(readErr, home.ErrNotFound) || errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return nil, readErr
		}
		if card.MergedIntoCardID != "" {
			allMerged = append(allMerged, card)
		}
	}
	if statDir(dir) == stamp {
		s.archivedMerges.mu.Lock()
		s.archivedMerges.loaded = true
		s.archivedMerges.stamp = stamp
		s.archivedMerges.cards = cloneCards(allMerged)
		s.archivedMerges.mu.Unlock()
	}
	return allMerged, nil
}

func (s *Store) projectsFrom(data replica.PeerData) ([]model.Project, map[string]string, error) {
	checkouts, err := s.checkoutsFrom(data)
	if err != nil {
		return nil, nil, err
	}
	checkoutsByProject := make(map[string][]model.Checkout, len(checkouts))
	for _, checkout := range checkouts {
		checkoutsByProject[checkout.ProjectID] = append(checkoutsByProject[checkout.ProjectID], checkout)
	}
	redirects := map[string]string{}
	projects := []model.Project{}
	for _, id := range replica.EntityIDs(data, "project", "identity") {
		canonical := CanonicalProjectID(data, id)
		if canonical != id {
			redirects[id] = canonical
			continue
		}
		fields, conflicts := replica.EntityFields(data, "project", id)
		if len(fields["name"]) == 0 || len(fields["archived"]) == 0 {
			continue
		}
		var project model.Project
		if err = replica.DecodeFields(fields, &project); err != nil {
			return nil, nil, err
		}
		project.SharedBase, project.ConflictKeys = fields, conflicts
		project.Checkouts = append([]model.Checkout(nil), checkoutsByProject[id]...)
		var local []model.Checkout
		for _, checkout := range project.Checkouts {
			if checkout.Path != "" && !checkout.Detached {
				local = append(local, checkout)
			}
		}
		if len(local) == 1 {
			project.Path = local[0].Path
			project.ValidationCommands = local[0].ValidationCommands
		}
		if project.UpdatedAt == "" {
			project.UpdatedAt = project.CreatedAt
		}
		projects = append(projects, project)
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].Name == projects[j].Name {
			return projects[i].ID < projects[j].ID
		}
		return strings.ToLower(projects[i].Name) < strings.ToLower(projects[j].Name)
	})
	return projects, redirects, data.Err()
}

func (s *Store) boardsFrom(data replica.PeerData) ([]model.Board, error) {
	result := []model.Board{}
	var references map[string][]string
	type boardLabel struct {
		label     model.Label
		conflicts []string
	}
	labelsByBoard := map[string][]boardLabel{}
	for _, labelID := range replica.EntityIDs(data, "label", "identity") {
		labelFields, lc := replica.EntityFields(data, "label", labelID)
		var label struct {
			model.Label
			BoardID string `json:"boardId"`
			Deleted bool   `json:"deleted"`
		}
		if err := replica.DecodeFields(labelFields, &label); err != nil {
			return nil, err
		}
		if !label.Deleted && label.BoardID != "" {
			labelsByBoard[label.BoardID] = append(labelsByBoard[label.BoardID], boardLabel{label: label.Label, conflicts: lc})
		}
	}
	for _, id := range replica.EntityIDs(data, "board", "identity") {
		fields, conflicts := replica.EntityFields(data, "board", id)
		var board model.Board
		if err := replica.DecodeFields(fields, &board); err != nil {
			return nil, err
		}
		board.ProjectID = CanonicalProjectID(data, board.ProjectID)
		if !sharedEntityReady(data, "project", board.ProjectID) || len(fields["name"]) == 0 || len(fields["workflow"]) == 0 {
			continue
		}
		retiredRec := data.Record(crdt.Key("board", id+".retired"))
		var boardRefs []string
		if boardRetirementRequested(retiredRec) {
			if references == nil {
				references = boardReferenceIndex(data)
			}
			boardRefs = references[id]
		}
		projectBoardRetirement(&board, retiredRec, boardRefs)
		for _, entry := range labelsByBoard[id] {
			board.Labels = append(board.Labels, entry.label)
			conflicts = append(conflicts, entry.conflicts...)
		}
		fields["labels"] = replica.RawValue(board.Labels)
		board.SharedBase, board.ConflictKeys = fields, conflicts
		if board.UpdatedAt == "" {
			board.UpdatedAt = board.CreatedAt
		}
		result = append(result, hydrateBoard(board))
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Name == result[j].Name {
			return result[i].ID < result[j].ID
		}
		return result[i].Name < result[j].Name
	})
	return result, data.Err()
}

func (s *Store) activeCardsFrom(ctx context.Context, data replica.PeerData) ([]model.Card, error) {
	paths, err := home.ListMarkdown(s.home.CardDir())
	if err != nil {
		return nil, err
	}
	result := make([]model.Card, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		local, err := s.readLocalCard(path)
		if errors.Is(err, home.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		item, ok, err := SharedCard(data, local.ID, local)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		seen[item.ID] = true
		if !item.Archived {
			result = append(result, item)
		}
	}
	for _, id := range replica.ActiveItemIDs(data) {
		if seen[id] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var local model.Card
		if home.ValidFileID(id) {
			if archivedLocal, readErr := s.readLocalCard(filepath.Join(s.home.ArchivedCardDir(), id+".md")); readErr == nil {
				local = archivedLocal
			} else if !errors.Is(readErr, home.ErrNotFound) {
				return nil, readErr
			}
		}
		card, ready, err := SharedCard(data, id, local)
		if err != nil {
			return nil, err
		}
		if ready && !card.Archived {
			result = append(result, card)
		}
	}
	materializeCardPositions(result)
	return result, data.Err()
}

type itemOrderEntry struct {
	lane     string
	orderKey string
	id       string
}

func itemOrderLess(a, b itemOrderEntry) bool {
	if a.lane != b.lane {
		return a.lane < b.lane
	}
	if a.orderKey != b.orderKey {
		return a.orderKey < b.orderKey
	}
	return a.id < b.id
}

// archivedReadyOrderKeys collects the (lane, orderKey, id) sort keys of ready
// archived items directly from the replica without touching local card files
// or owner hooks. GlobalState uses these to assign card positions identical to
// AccountView (which numbers over all ready items before hiding archived ones).
func archivedReadyOrderKeys(data replica.PeerData) []itemOrderEntry {
	activeIDs := replica.ActiveItemIDs(data)
	activeSet := make(map[string]struct{}, len(activeIDs))
	for _, id := range activeIDs {
		activeSet[id] = struct{}{}
	}
	allIDs := replica.EntityIDs(data, "item", "identity")
	if len(allIDs) <= len(activeSet) {
		return nil
	}
	canonicalProjects := map[string]string{}
	projectReady := map[string]bool{}
	checkoutReady := map[string]bool{}
	boardReady := map[string]bool{}

	isProjectReady := func(id string) bool {
		if id == "" {
			return false
		}
		canonical, seen := canonicalProjects[id]
		if !seen {
			canonical = CanonicalProjectID(data, id)
			canonicalProjects[id] = canonical
		}
		if ready, ok := projectReady[canonical]; ok {
			return ready
		}
		ready := sharedEntityReady(data, "project", canonical)
		projectReady[canonical] = ready
		return ready
	}
	isCheckoutReady := func(id string) bool {
		if id == "" {
			return false
		}
		if ready, ok := checkoutReady[id]; ok {
			return ready
		}
		ready := sharedEntityReady(data, "checkout", id)
		checkoutReady[id] = ready
		return ready
	}
	isBoardReady := func(id string) bool {
		if id == "" {
			return false
		}
		if ready, ok := boardReady[id]; ok {
			return ready
		}
		ready := sharedEntityReady(data, "board", id)
		boardReady[id] = ready
		return ready
	}

	orders := make([]itemOrderEntry, 0, len(allIDs)-len(activeSet))
	for _, id := range allIDs {
		if _, isActive := activeSet[id]; isActive {
			continue
		}
		identRaw, ok := replica.SelectedRaw(data, crdt.Key("item", id+".identity"))
		if !ok || len(identRaw) == 0 {
			continue
		}
		if titleRaw, ok := replica.SelectedRaw(data, crdt.Key("item", id+".title")); !ok || len(titleRaw) == 0 {
			continue
		}
		placeRaw, ok := replica.SelectedRaw(data, crdt.Key("item", id+".placement"))
		if !ok || len(placeRaw) == 0 {
			continue
		}
		if !replica.ItemArchived(data, id) {
			if archRaw, ok := replica.SelectedRaw(data, crdt.Key("item", id+".archived")); !ok || len(archRaw) == 0 {
				continue
			}
		}
		var ident struct {
			ProjectID  string `json:"projectId"`
			CheckoutID string `json:"checkoutId"`
			Scope      string `json:"scope"`
		}
		if json.Unmarshal(identRaw, &ident) != nil {
			continue
		}
		var place struct {
			BoardID  string `json:"boardId"`
			Lane     string `json:"lane"`
			OrderKey string `json:"orderKey"`
		}
		if json.Unmarshal(placeRaw, &place) != nil {
			continue
		}
		if !isProjectReady(ident.ProjectID) || !isCheckoutReady(ident.CheckoutID) {
			continue
		}
		if ident.Scope == model.ConversationScopeBoard && !isBoardReady(place.BoardID) {
			continue
		}
		orders = append(orders, itemOrderEntry{lane: place.Lane, orderKey: place.OrderKey, id: id})
	}
	sort.Slice(orders, func(i, j int) bool { return itemOrderLess(orders[i], orders[j]) })
	return orders
}

func (s *Store) globalPositionsFor(snap *directorySnapshot) (map[string]int64, error) {
	_, data, err := s.replica.ListSnapshot()
	defer data.Close()
	if err != nil {
		return nil, err
	}
	archivedOrders := archivedReadyOrderKeys(data)
	if err := data.Err(); err != nil {
		return nil, err
	}
	if len(archivedOrders) == 0 {
		return nil, nil
	}
	positions := make(map[string]int64, len(snap.activeCards))
	for i, card := range snap.activeCards {
		entry := itemOrderEntry{lane: card.Lane, orderKey: card.OrderKey, id: card.ID}
		before := sort.Search(len(archivedOrders), func(j int) bool {
			return !itemOrderLess(archivedOrders[j], entry)
		})
		positions[card.ID] = int64(i+before+1) * 1024
	}
	return positions, nil
}

func cloneRawMap(source map[string]json.RawMessage) map[string]json.RawMessage {
	if source == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(source))
	for k, v := range source {
		out[k] = bytes.Clone(v)
	}
	return out
}

func cloneValidationCommands(source []model.ValidationCommand) []model.ValidationCommand {
	if source == nil {
		return nil
	}
	out := make([]model.ValidationCommand, len(source))
	for i, cmd := range source {
		cmd.Arguments = slices.Clone(cmd.Arguments)
		cmd.Environment = home.CloneStringMap(cmd.Environment)
		out[i] = cmd
	}
	return out
}

func cloneCheckout(c model.Checkout) model.Checkout {
	c.ValidationCommands = cloneValidationCommands(c.ValidationCommands)
	return c
}

func cloneProject(p model.Project) model.Project {
	if p.Checkouts != nil {
		checkouts := make([]model.Checkout, len(p.Checkouts))
		for i, c := range p.Checkouts {
			checkouts[i] = cloneCheckout(c)
		}
		p.Checkouts = checkouts
	}
	p.ConflictKeys = slices.Clone(p.ConflictKeys)
	p.SharedBase = cloneRawMap(p.SharedBase)
	p.Hostnames = slices.Clone(p.Hostnames)
	p.ValidationCommands = cloneValidationCommands(p.ValidationCommands)
	return p
}

func cloneProjects(source []model.Project) []model.Project {
	if source == nil {
		return nil
	}
	out := make([]model.Project, len(source))
	for i, p := range source {
		out[i] = cloneProject(p)
	}
	return out
}

func cloneBoard(b model.Board) model.Board {
	if b.RetirementVersions != nil {
		versions := make([]model.BoardRetirementVersion, len(b.RetirementVersions))
		for i, v := range b.RetirementVersions {
			v.Clock = maps.Clone(v.Clock)
			versions[i] = v
		}
		b.RetirementVersions = versions
	}
	b.RetirementReferences = slices.Clone(b.RetirementReferences)
	b.ConflictKeys = slices.Clone(b.ConflictKeys)
	b.SharedBase = cloneRawMap(b.SharedBase)
	b.Hostnames = slices.Clone(b.Hostnames)
	b.Labels = slices.Clone(b.Labels)
	b.Lanes = slices.Clone(b.Lanes)
	return b
}

func cloneBoards(source []model.Board) []model.Board {
	if source == nil {
		return nil
	}
	out := make([]model.Board, len(source))
	for i, b := range source {
		out[i] = cloneBoard(b)
	}
	return out
}

func cloneCard(c model.Card) model.Card {
	if c.StateFields != nil {
		fields := make([]model.CardStateField, len(c.StateFields))
		for i, f := range c.StateFields {
			if f.Versions != nil {
				versions := make([]model.CardStateVersion, len(f.Versions))
				for j, v := range f.Versions {
					v.Clock = maps.Clone(v.Clock)
					if v.Value != nil {
						val := cloneCard(*v.Value)
						v.Value = &val
					}
					versions[j] = v
				}
				f.Versions = versions
			}
			fields[i] = f
		}
		c.StateFields = fields
	}
	c.ConflictKeys = slices.Clone(c.ConflictKeys)
	c.SharedBase = cloneRawMap(c.SharedBase)
	if c.MergeParts != nil {
		parts := make([]model.UIMessagePart, len(c.MergeParts))
		for i, p := range c.MergeParts {
			p.Input = bytes.Clone(p.Input)
			p.Output = bytes.Clone(p.Output)
			p.Data = bytes.Clone(p.Data)
			parts[i] = p
		}
		c.MergeParts = parts
	}
	if c.TokenUsage != nil {
		u := *c.TokenUsage
		c.TokenUsage = &u
	}
	c.ProviderOptions = home.CloneStringMap(c.ProviderOptions)
	c.LabelIDs = slices.Clone(c.LabelIDs)
	if c.Origin != nil {
		o := *c.Origin
		c.Origin = &o
	}
	if c.Workspace != nil {
		w := *c.Workspace
		c.Workspace = &w
	}
	if c.PullRequest != nil {
		pr := *c.PullRequest
		c.PullRequest = &pr
	}
	return c
}

func cloneCards(source []model.Card) []model.Card {
	if source == nil {
		return nil
	}
	out := make([]model.Card, len(source))
	for i, c := range source {
		out[i] = cloneCard(c)
	}
	return out
}
