package kanban

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/platform/fault"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/leases"
	"github.com/dbpprt/dieter/internal/store/replica"
)

// Public mutations retain the central Store write lock and change-count transaction.
// Unexported projection helpers run within their caller's existing lock boundary.

type CreateCardInput struct {
	Project, Board, ID, Lane, Title, Prompt, Provider, Model, Effort string
	CheckoutID                                                       string
	WorkspaceMode, WorkspaceBranch, WorkspaceBaseBranch              string
	WorkspaceBaseRemote, RemotePublishMode                           string
	LabelIDs                                                         []string
	ProviderOptions                                                  map[string]string
	Origin                                                           *model.CardOrigin
	VaultAccess, MailAccess, HomeAssistantAccess                     bool
}

func stringMapsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

type CardFilter struct {
	Project, Board, Lane, Runtime, Query, Label, Scope string
	Limit                                              int
	IncludeArchived                                    bool
}

func ValidLane(board model.Board, lane string) bool {
	for _, candidate := range board.Lanes {
		if candidate.ID == strings.ToLower(lane) || strings.EqualFold(candidate.Name, lane) {
			return true
		}
	}
	return false
}

func canonicalLane(board model.Board, lane string) string {
	for _, candidate := range board.Lanes {
		if candidate.ID == strings.ToLower(lane) || strings.EqualFold(candidate.Name, lane) {
			return candidate.ID
		}
	}
	return ""
}

func (s *Store) CreateCard(input CreateCardInput) (model.Card, error) {
	if strings.TrimSpace(input.ID) == "" {
		input.ID = home.NewID("c_")
	}
	if !home.ValidFileID(input.ID) {
		return model.Card{}, fault.New(fault.Invalid, "card ID is invalid")
	}
	project, err := s.ProjectForCheckout(input.Project, input.CheckoutID)
	if err != nil {
		return model.Card{}, err
	}
	board, err := s.ResolveBoard(project.ID, input.Board)
	if err != nil {
		return model.Card{}, err
	}
	lane := input.Lane
	if lane == "" {
		lane = model.LaneTodo
	}
	if !ValidLane(board, lane) {
		return model.Card{}, fault.Invalidf("lane %q is not part of the %s workflow", lane, board.Workflow)
	}
	if strings.TrimSpace(input.Title) == "" {
		return model.Card{}, fault.New(fault.Invalid, "card title is required")
	}
	labelIDs, err := ValidateCardLabels(board, input.LabelIDs)
	if err != nil {
		return model.Card{}, err
	}
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	if _, err := s.ResolveBoard(project.ID, board.ID); err != nil {
		return model.Card{}, err
	}

	if s.cardExists(input.ID) {
		return model.Card{}, fault.Invalidf("card already exists")
	}
	existing, _ := s.ListCards(CardFilter{Board: board.ID, Lane: canonicalLane(board, lane)})
	workspaceMode, err := NormalizeWorkspaceMode(input.WorkspaceMode)
	if err != nil {
		return model.Card{}, err
	}
	if workspaceMode == model.WorkspaceModeProject {
		input.WorkspaceBranch, input.WorkspaceBaseBranch = "", ""
	}
	baseRemote := strings.TrimSpace(input.WorkspaceBaseRemote)
	if baseRemote == "" {
		baseRemote = strings.TrimSpace(board.BaseRemote)
	}
	if baseRemote == "" {
		baseRemote = strings.TrimSpace(project.BaseRemote)
	}
	remotePublishMode, err := normalizeRemotePublishMode(input.RemotePublishMode)
	if err != nil {
		return model.Card{}, err
	}
	if strings.TrimSpace(input.RemotePublishMode) == "" {
		remotePublishMode = board.RemotePublishMode
	}
	checkout, err := s.LocalCheckout(project.ID, input.CheckoutID)
	if err != nil {
		return model.Card{}, err
	}
	now := home.Timestamp()
	item := model.Card{ID: input.ID, OwnerDaemonID: checkout.DaemonID, CheckoutID: checkout.ID, Scope: model.ConversationScopeBoard, ProjectID: project.ID, BoardID: board.ID, Lane: canonicalLane(board, lane), Position: int64(len(existing)+1) * 1024, Title: strings.TrimSpace(input.Title), InitialPrompt: strings.TrimSpace(input.Prompt), Provider: input.Provider, Model: input.Model, Effort: input.Effort, ProviderOptions: home.CloneStringMap(input.ProviderOptions), Runtime: "idle", RuntimeUpdatedAt: now, LastActivityAt: now, PhaseChangedAt: now, CreatedAt: now, UpdatedAt: now, LabelIDs: labelIDs, Origin: input.Origin, WorkspaceMode: workspaceMode, WorkspaceBranch: strings.TrimSpace(input.WorkspaceBranch), WorkspaceBaseBranch: strings.TrimSpace(input.WorkspaceBaseBranch), WorkspaceBaseRemote: baseRemote, RemotePublishMode: remotePublishMode, VaultAccess: input.VaultAccess, MailAccess: input.MailAccess, HomeAssistantAccess: input.HomeAssistantAccess}
	item.OrderKey, err = s.MoveOrderKey(item, nil)
	if err != nil {
		return model.Card{}, err
	}
	return s.SaveCard(item)
}

func (s *Store) CreateChat(input CreateCardInput) (model.Card, error) {
	if strings.TrimSpace(input.ID) == "" {
		input.ID = home.NewID("c_")
	}
	if !home.ValidFileID(input.ID) {
		return model.Card{}, fault.New(fault.Invalid, "chat ID is invalid")
	}
	project, err := s.ProjectForCheckout(input.Project, input.CheckoutID)
	if err != nil {
		return model.Card{}, err
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return model.Card{}, fault.New(fault.Invalid, "chat title is required")
	}
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	if s.cardExists(input.ID) {
		return model.Card{}, fault.New(fault.Invalid, "chat already exists")
	}
	existing, _ := s.ListCards(CardFilter{Project: project.ID, Scope: model.ConversationScopeChat})
	workspaceMode, err := NormalizeWorkspaceMode(input.WorkspaceMode)
	if err != nil {
		return model.Card{}, err
	}
	if workspaceMode == model.WorkspaceModeProject {
		input.WorkspaceBranch, input.WorkspaceBaseBranch = "", ""
	}
	baseRemote := strings.TrimSpace(input.WorkspaceBaseRemote)
	if baseRemote == "" {
		baseRemote = strings.TrimSpace(project.BaseRemote)
	}
	remotePublishMode, err := normalizeRemotePublishMode(input.RemotePublishMode)
	if err != nil {
		return model.Card{}, err
	}
	checkout, err := s.LocalCheckout(project.ID, input.CheckoutID)
	if err != nil {
		return model.Card{}, err
	}
	now := home.Timestamp()
	item := model.Card{ID: input.ID, OwnerDaemonID: checkout.DaemonID, CheckoutID: checkout.ID, Scope: model.ConversationScopeChat, ProjectID: project.ID, Position: int64(len(existing)+1) * 1024, Title: title, InitialPrompt: strings.TrimSpace(input.Prompt), Provider: input.Provider, Model: input.Model, Effort: input.Effort, ProviderOptions: home.CloneStringMap(input.ProviderOptions), Runtime: "idle", RuntimeUpdatedAt: now, LastActivityAt: now, PhaseChangedAt: now, CreatedAt: now, UpdatedAt: now, WorkspaceMode: workspaceMode, WorkspaceBranch: strings.TrimSpace(input.WorkspaceBranch), WorkspaceBaseBranch: strings.TrimSpace(input.WorkspaceBaseBranch), WorkspaceBaseRemote: baseRemote, RemotePublishMode: remotePublishMode, VaultAccess: input.VaultAccess, MailAccess: input.MailAccess, HomeAssistantAccess: input.HomeAssistantAccess}
	item.OrderKey, err = s.MoveOrderKey(item, nil)
	if err != nil {
		return model.Card{}, err
	}
	return s.SaveCard(item)
}

func (s *Store) cardExists(id string) bool {
	for _, dir := range []string{s.home.CardDir(), s.home.ArchivedCardDir()} {
		if _, err := os.Stat(filepath.Join(dir, id+".md")); err == nil {
			return true
		}
	}
	return false
}

func (s *Store) ListAllCards(includeArchived bool) ([]model.Card, error) {
	if !includeArchived {
		snap, err := s.loadDirectory(context.Background())
		if err != nil {
			return nil, err
		}
		return cloneCards(snap.activeCards), nil
	}
	return s.listCardsContext(context.Background(), true)
}

func (s *Store) listCardsContext(ctx context.Context, includeArchived bool) ([]model.Card, error) {
	// One snapshot for the whole list: a snapshot per card (readCard) cost a
	// transaction and cold caches for every card and its dependencies.
	_, data, err := s.replica.ListSnapshot()
	defer data.Close()
	if err != nil {
		return nil, err
	}
	if !includeArchived {
		return s.activeCardsFrom(ctx, data)
	}
	paths, err := home.ListMarkdown(s.home.CardDir())
	if err != nil {
		return nil, err
	}
	archived, archivedErr := home.ListMarkdown(s.home.ArchivedCardDir())
	if archivedErr != nil {
		return nil, archivedErr
	}
	paths = append(paths, archived...)
	result := make([]model.Card, 0, len(paths))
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
		result = append(result, item)
	}
	seen := make(map[string]bool, len(result))
	for _, card := range result {
		seen[card.ID] = true
	}
	for _, id := range replica.EntityIDs(data, "item", "identity") {
		if !seen[id] {
			card, ready, err := SharedCard(data, id, model.Card{})
			if err != nil {
				return nil, err
			}
			if ready {
				result = append(result, card)
			}
		}
	}
	materializeCardPositions(result)
	return result, data.Err()
}

func (s *Store) readCard(path string) (model.Card, error) {
	item, err := s.readLocalCard(path)
	if err != nil {
		return model.Card{}, err
	}
	return s.overlayCard(item)
}

// readLocalCard reads a card file and its owner-only details without the
// shared overlay: placement, title and runtime may lag the peer store.
func (s *Store) readLocalCard(path string) (model.Card, error) {
	item, err := s.readLocalCardRaw(path)
	if err != nil {
		return model.Card{}, err
	}
	// Owner-only details live in other aggregates (workspace, pull request,
	// transcript), which the composition root connects.
	if summary := s.hooks.WorkspaceSummary; summary != nil {
		if workspace := summary(item.ID); workspace != nil {
			item.Workspace = workspace
		}
	}
	if summary := s.hooks.PullRequestSummary; summary != nil {
		if pullRequest := summary(item.ID); pullRequest != nil {
			item.PullRequest = pullRequest
		}
	}
	if usage := s.hooks.TokenUsage; usage != nil {
		item.TokenUsage = usage(item.ID)
	}
	return item, nil
}

// OwnedCards returns the live cards and chats this machine runs, read from
// their local files without the shared overlay. Owner-only details (prompt,
// workspace, pull request, token usage, agent options) are exact; shared
// fields come from the peer store instead.
func (s *Store) OwnedCards(ctx context.Context) ([]model.Card, error) {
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
	result := make([]model.Card, 0, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item, err := s.readLocalCard(path)
		if errors.Is(err, home.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if item.OwnerDaemonID == identity.DaemonID && !item.Archived {
			result = append(result, item)
		}
	}
	return result, nil
}

func (s *Store) ListCards(filter CardFilter) ([]model.Card, error) {
	if !filter.IncludeArchived {
		snap, err := s.loadDirectory(context.Background())
		if err != nil {
			return nil, err
		}
		return filterCardsFromSnap(snap, filter)
	}
	projectID, boardID := "", ""
	activeProjects := map[string]bool{}
	if filter.Project != "" {
		project, err := s.ResolveProject(filter.Project)
		if err != nil {
			return nil, err
		}
		projectID = project.ID
	}
	if filter.Board != "" {
		board, err := s.ResolveArchiveBoard(projectID, filter.Board)
		if err != nil {
			return nil, err
		}
		boardID = board.ID
	}
	if projectID == "" {
		projects, err := s.listProjects()
		if err != nil {
			return nil, err
		}
		for _, project := range projects {
			if !project.Archived {
				activeProjects[project.ID] = true
			}
		}
	}
	items, err := s.ListAllCards(true)
	if err != nil {
		return nil, err
	}
	laneLower := strings.ToLower(filter.Lane)
	result := make([]model.Card, 0, len(items))
	for _, item := range items {
		if projectID == "" && !activeProjects[item.ProjectID] || projectID != "" && item.ProjectID != projectID || boardID != "" && item.BoardID != boardID || filter.Scope != "" && item.Scope != filter.Scope || filter.Lane != "" && item.Lane != laneLower || filter.Runtime != "" && item.Runtime != filter.Runtime {
			continue
		}
		if filter.Label != "" && !containsString(item.LabelIDs, filter.Label) {
			continue
		}
		if filter.Query != "" && !containsFold(item.Title+"\n"+item.InitialPrompt+"\n"+item.Summary, filter.Query) {
			continue
		}
		result = append(result, item)
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].Lane != result[j].Lane {
			return result[i].Lane < result[j].Lane
		}
		return result[i].Position < result[j].Position
	})
	if filter.Limit > 0 && len(result) > filter.Limit {
		result = result[:filter.Limit]
	}
	return result, nil
}

func resolveBoardFromSnap(snap *directorySnapshot, projectID, ref string) (model.Board, error) {
	var boards []model.Board
	if projectID != "" {
		boards = snap.boardsByProject[projectID]
	} else {
		boards = make([]model.Board, 0, len(snap.activeBoards))
		for _, item := range snap.activeBoards {
			if snap.activeProjectSet[item.ProjectID] {
				boards = append(boards, item)
			}
		}
	}
	if ref == "" && len(boards) == 1 {
		return boards[0], nil
	}
	for _, item := range boards {
		if home.MatchRef(ref, item.ID, item.Name) {
			return item, nil
		}
	}
	return model.Board{}, fmt.Errorf("board %q: %w", ref, home.ErrNotFound)
}

func filterCardsFromSnap(snap *directorySnapshot, filter CardFilter) ([]model.Card, error) {
	projectID, boardID := "", ""
	if filter.Project != "" {
		project, err := resolveProject(snap.activeProjects, snap.canonicalProjectRef(filter.Project))
		if err != nil {
			return nil, err
		}
		projectID = project.ID
	}
	if filter.Board != "" {
		board, err := resolveBoardFromSnap(snap, projectID, filter.Board)
		if err != nil {
			return nil, err
		}
		boardID = board.ID
	}
	var buckets [][]model.Card
	if projectID != "" {
		switch filter.Scope {
		case model.ConversationScopeBoard:
			buckets = [][]model.Card{snap.activeCardsByProject[projectID]}
		case model.ConversationScopeChat:
			buckets = [][]model.Card{snap.activeChatsByProject[projectID]}
		default:
			buckets = [][]model.Card{snap.activeCardsByProject[projectID], snap.activeChatsByProject[projectID]}
		}
	} else {
		buckets = [][]model.Card{snap.activeCards}
	}
	laneLower := strings.ToLower(filter.Lane)
	matched := make([]model.Card, 0)
	for _, bucket := range buckets {
		for _, item := range bucket {
			if projectID == "" && !snap.activeProjectSet[item.ProjectID] || projectID != "" && item.ProjectID != projectID || boardID != "" && item.BoardID != boardID || filter.Scope != "" && item.Scope != filter.Scope || filter.Lane != "" && item.Lane != laneLower || filter.Runtime != "" && item.Runtime != filter.Runtime {
				continue
			}
			if item.Archived {
				continue
			}
			if filter.Label != "" && !containsString(item.LabelIDs, filter.Label) {
				continue
			}
			if filter.Query != "" && !containsFold(item.Title+"\n"+item.InitialPrompt+"\n"+item.Summary, filter.Query) {
				continue
			}
			matched = append(matched, item)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].Lane != matched[j].Lane {
			return matched[i].Lane < matched[j].Lane
		}
		return matched[i].Position < matched[j].Position
	})
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return cloneCards(matched), nil
}

func (s *Store) ResolveCard(ref string) (model.Card, error) {
	if home.ValidFileID(ref) {
		for _, dir := range []string{s.home.CardDir(), s.home.ArchivedCardDir()} {
			item, err := s.readCard(filepath.Join(dir, ref+".md"))
			if err == nil {
				return item, nil
			}
			if !errors.Is(err, home.ErrNotFound) {
				return model.Card{}, err
			}
		}
	}
	_, data, err := s.replica.Snapshot()
	defer data.Close()
	if err != nil {
		return model.Card{}, err
	}
	if card, ok, err := SharedCard(data, ref, model.Card{}); err != nil {
		return model.Card{}, err
	} else if ok {
		return card, nil
	}
	return model.Card{}, fmt.Errorf("card %q: %w", ref, home.ErrNotFound)
}

type CardCacheInput struct {
	Title, Provider, Model, Runtime, Summary string
	Effort                                   *string
	ProviderOptions                          map[string]string
	ProviderAccountKey                       *string
}

func (s *Store) UpdateCardCache(ref string, input CardCacheInput) (model.Card, error) {
	write, err := s.home.BeginConditionalWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer write.Finish()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if err = s.RequireLocalCard(item); err != nil {
		return model.Card{}, err
	}
	title := item.Title
	if input.Title != "" {
		title = input.Title
	}
	provider, modelName, effort, runtime, summary := item.Provider, item.Model, item.Effort, item.Runtime, item.Summary
	providerAccountKey := item.ProviderAccountKey
	providerOptions := item.ProviderOptions
	if input.Provider != "" {
		provider = input.Provider
	}
	if input.Model != "" {
		modelName = input.Model
	}
	if input.Effort != nil {
		effort = *input.Effort
	}
	if input.ProviderOptions != nil {
		providerOptions = home.CloneStringMap(input.ProviderOptions)
	}
	if input.ProviderAccountKey != nil {
		providerAccountKey = strings.TrimSpace(*input.ProviderAccountKey)
	}
	if input.Runtime != "" {
		runtime = input.Runtime
	}
	if input.Summary != "" {
		summary = input.Summary
	}
	if title == item.Title && provider == item.Provider && providerAccountKey == item.ProviderAccountKey && modelName == item.Model && effort == item.Effort && stringMapsEqual(providerOptions, item.ProviderOptions) && runtime == item.Runtime && summary == item.Summary {
		return item, nil
	}
	if err := write.Prepare(home.MetadataChange); err != nil {
		return model.Card{}, err
	}
	if item.Title != title {
		item.TitleRevision++
	}
	item.UpdatedAt = home.Timestamp()
	if runtime != item.Runtime {
		item.RuntimeUpdatedAt = item.UpdatedAt
	}
	item.Title = title
	item.Provider, item.ProviderAccountKey, item.Model, item.Effort, item.ProviderOptions, item.Runtime, item.Summary = provider, providerAccountKey, modelName, effort, providerOptions, runtime, summary
	return s.SaveCard(item)
}

func (s *Store) MarkPromptSent(ref string) (model.Card, error) {
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if err = s.RequireLocalCard(item); err != nil {
		return model.Card{}, err
	}
	if item.InitialPromptSentAt == "" {
		item.InitialPromptSentAt = home.Timestamp()
	}
	if item.Scope == model.ConversationScopeBoard && item.Lane != model.LaneRunning {
		item.Lane = model.LaneRunning
		item.OrderKey, err = s.MoveOrderKey(item, nil)
		if err != nil {
			return model.Card{}, err
		}
	}
	item.Runtime, item.PhaseChangedAt, item.UpdatedAt = "starting", home.Timestamp(), home.Timestamp()
	item.RuntimeUpdatedAt = item.UpdatedAt
	return s.SaveCard(item)
}

func (s *Store) RenameCard(ref, title string) (model.Card, error) {
	if strings.TrimSpace(title) == "" {
		return model.Card{}, fault.New(fault.Invalid, "title is required")
	}
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if item.LastActivityAt == "" {
		item.LastActivityAt = item.UpdatedAt
	}
	item.Title, item.UpdatedAt = strings.TrimSpace(title), home.Timestamp()
	item.TitleRevision++
	return s.SaveCard(item)
}

type DraftAgentSettings struct {
	Provider, Model, Effort string
	ProviderOptions         map[string]string
}

func (s *Store) UpdateCard(ref, title, initialPrompt string, settings ...DraftAgentSettings) (model.Card, error) {
	title, initialPrompt = strings.TrimSpace(title), strings.TrimSpace(initialPrompt)
	if title == "" {
		return model.Card{}, fault.New(fault.Invalid, "title is required")
	}
	if initialPrompt == "" {
		return model.Card{}, fault.New(fault.Invalid, "agent task is required")
	}
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if err = s.RequireLocalCard(item); err != nil {
		return model.Card{}, err
	}
	if initialPrompt != item.InitialPrompt && item.InitialPromptSentAt != "" {
		return model.Card{}, fault.New(fault.Invalid, "agent task can only be edited before it is sent")
	}
	if item.MergePending {
		return model.Card{}, fault.New(fault.Invalid, "card merge is pending")
	}
	if len(settings) > 0 {
		active, leaseErr := s.leases.CardActive(item.ID)
		if leaseErr != nil {
			return model.Card{}, leaseErr
		}
		if item.InitialPromptSentAt != "" || active {
			return model.Card{}, fault.New(fault.Invalid, "agent settings can only be edited before the initial task is sent")
		}
		config := settings[0]
		item.Provider, item.Model, item.Effort, item.ProviderOptions = config.Provider, config.Model, config.Effort, config.ProviderOptions
	}
	if len(settings) == 0 && title == item.Title && initialPrompt == item.InitialPrompt {
		return item, nil
	}
	if item.LastActivityAt == "" {
		item.LastActivityAt = item.UpdatedAt
	}
	item.Title, item.InitialPrompt, item.UpdatedAt = title, initialPrompt, home.Timestamp()
	item.TitleRevision++
	return s.SaveCard(item)
}

func (s *Store) PinChat(ref string, pinned bool) (model.Card, error) {
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if item.Scope != model.ConversationScopeChat {
		return model.Card{}, fault.New(fault.Invalid, "only standalone chats can be pinned")
	}
	if item.LastActivityAt == "" {
		item.LastActivityAt = item.UpdatedAt
	}
	item.Pinned, item.UpdatedAt = pinned, home.Timestamp()
	return s.SaveCard(item)
}

func (s *Store) UpdateCardWorkspaceSelection(ref, mode, branch, baseBranch, baseRemote, remotePublishMode string, allowStarted bool) (model.Card, error) {
	mode, err := NormalizeWorkspaceMode(mode)
	if err != nil {
		return model.Card{}, err
	}
	remotePublishMode, err = normalizeRemotePublishMode(remotePublishMode)
	if err != nil {
		return model.Card{}, err
	}
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if err = s.RequireLocalCard(item); err != nil {
		return model.Card{}, err
	}
	if !allowStarted && item.InitialPromptSentAt != "" {
		return model.Card{}, fault.New(fault.Invalid, "workspace mode is locked after the first agent turn")
	}
	item.WorkspaceMode = mode
	if mode == model.WorkspaceModeWorktree {
		item.WorkspaceBranch = strings.TrimSpace(branch)
		item.WorkspaceBaseBranch = strings.TrimSpace(baseBranch)
	} else {
		item.WorkspaceBranch, item.WorkspaceBaseBranch = "", ""
	}
	item.WorkspaceBaseRemote = strings.TrimSpace(baseRemote)
	item.RemotePublishMode = remotePublishMode
	item.UpdatedAt = home.Timestamp()
	return s.SaveCard(item)
}

func (s *Store) ArchiveCard(ref string, archived bool) (model.Card, error) {
	release, err := s.home.BeginWrite()
	if err != nil {
		return model.Card{}, err
	}
	defer release()
	item, err := s.ResolveCard(ref)
	if err != nil {
		return model.Card{}, err
	}
	if archived {
		activeLeases, leaseErr := s.leases.Active()
		if leaseErr != nil {
			return model.Card{}, leaseErr
		}
		for _, lease := range activeLeases {
			if lease.CardID == item.ID {
				return model.Card{}, leases.ErrCardActive
			}
		}
	}
	item.Archived = archived
	item.DoneArchiveExempt = !archived && item.Scope == model.ConversationScopeBoard && item.Lane == model.LaneDone
	item.UpdatedAt = home.Timestamp()
	return s.SaveCard(item)
}

func (s *Store) ArchiveDoneCards(now time.Time) ([]model.Card, error) {
	possible, err := s.doneCardsPossiblyDueForArchive(now)
	if err != nil || len(possible) == 0 {
		return possible, err
	}
	release, err := s.home.BeginWriteLock()
	if err != nil {
		return nil, err
	}
	defer release()
	due, err := s.doneCardsDueForArchive(now)
	if err != nil || len(due) == 0 {
		return due, err
	}
	pending, err := s.home.PrepareMutation(home.MetadataChange)
	if err != nil {
		return nil, err
	}
	// Readers learn about the sweep like any other write.
	defer func() {
		_ = s.home.CommitMutation(pending)
		s.home.NotifyChanges()
	}()
	archived := make([]model.Card, 0, len(due))
	archivedAt := now.UTC().Format(time.RFC3339Nano)
	for _, card := range due {
		card.Archived, card.UpdatedAt = true, archivedAt
		if err := s.WriteCard(card); err != nil {
			return archived, err
		}
		archived = append(archived, card)
	}
	return archived, nil
}

func (s *Store) doneCardsPossiblyDueForArchive(now time.Time) ([]model.Card, error) {
	return s.doneCardsEligibleForArchive(now, nil)
}

func (s *Store) doneCardsDueForArchive(now time.Time) ([]model.Card, error) {
	activeLeases, err := s.leases.Active()
	if err != nil {
		return nil, err
	}
	activeCards := make(map[string]bool, len(activeLeases))
	for _, lease := range activeLeases {
		activeCards[lease.CardID] = true
	}
	return s.doneCardsEligibleForArchive(now, activeCards)
}

func (s *Store) doneCardsEligibleForArchive(now time.Time, activeCards map[string]bool) ([]model.Card, error) {
	snap, err := s.loadDirectory(context.Background())
	if err != nil {
		return nil, err
	}
	if len(snap.autoArchiveDelays) == 0 {
		return []model.Card{}, nil
	}
	identity, err := s.replica.PeerIdentity()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []model.Card{}, nil
		}
		return nil, err
	}
	due := make([]model.Card, 0)
	for _, card := range snap.activeCards {
		if card.OwnerDaemonID != identity.DaemonID {
			continue
		}
		delay, enabled := snap.autoArchiveDelays[card.BoardID]
		if !enabled || card.Scope != model.ConversationScopeBoard || card.Lane != model.LaneDone || card.Archived || card.DoneArchiveExempt || activeCards[card.ID] || model.RuntimeHoldsTurn(card.Runtime) {
			continue
		}
		phaseChangedAt, parseErr := time.Parse(time.RFC3339Nano, card.PhaseChangedAt)
		if parseErr != nil {
			phaseChangedAt, parseErr = time.Parse(time.RFC3339Nano, card.UpdatedAt)
		}
		if parseErr != nil || now.Before(phaseChangedAt.Add(delay)) {
			continue
		}
		due = append(due, cloneCard(card))
	}
	return due, nil
}

func (s *Store) CardDetail(ref string) (model.CardDetail, error) {
	return s.cardDetail(ref, s.ResolveBoard)
}

// ReadCardDetail is CardDetail for reading: an archived card can belong to a
// retired board (fork), which turns and other mutations must not reach.
func (s *Store) ReadCardDetail(ref string) (model.CardDetail, error) {
	return s.cardDetail(ref, s.ResolveArchiveBoard)
}

func (s *Store) cardDetail(ref string, resolveBoard func(projectID, ref string) (model.Board, error)) (model.CardDetail, error) {
	owner, err := s.ResolveCard(ref)
	if err != nil {
		return model.CardDetail{}, err
	}
	if err = s.RequireLocalCard(owner); err != nil {
		return model.CardDetail{}, err
	}

	card, err := s.ResolveCard(ref)
	if err != nil {
		return model.CardDetail{}, err
	}
	project, err := s.ProjectForCheckout(card.ProjectID, card.CheckoutID)
	if err != nil {
		return model.CardDetail{}, err
	}
	board := model.Board{}
	if card.Scope == model.ConversationScopeBoard {
		board, err = resolveBoard(project.ID, card.BoardID)
		if err != nil {
			return model.CardDetail{}, err
		}
	}
	return model.CardDetail{Card: card, Project: project, Board: board}, nil
}

func containsFold(value, query string) bool {
	return strings.Contains(strings.ToLower(value), strings.ToLower(query))
}
