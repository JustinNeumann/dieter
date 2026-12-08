package kanban

import (
	"context"
	"strings"
	"time"

	"github.com/dbpprt/dieter/internal/model"
)

// Public mutations retain the central Store write lock and change-count transaction.
// Unexported projection helpers run within their caller's existing lock boundary.

func (s *Store) State(projectRef string, filter CardFilter) (model.State, error) {
	if !filter.IncludeArchived {
		snap, err := s.loadDirectory(context.Background())
		if err != nil {
			return model.State{}, err
		}
		state := model.State{
			StorePath: s.home.Root,
			Projects:  cloneProjects(snap.activeProjects),
			Boards:    []model.Board{},
			Cards:     []model.Card{},
			Chats:     []model.Card{},
		}
		if len(snap.activeProjects) == 0 {
			if strings.TrimSpace(projectRef) != "" {
				_, err = resolveProject(snap.activeProjects, snap.canonicalProjectRef(projectRef))
				return model.State{}, err
			}
			return state, nil
		}
		project, err := resolveProject(snap.activeProjects, snap.canonicalProjectRef(projectRef))
		if err != nil && projectRef == "" {
			project = snap.activeProjects[0]
		} else if err != nil {
			return model.State{}, err
		}
		clonedProject := cloneProject(project)
		state.Project = &clonedProject
		if boards := snap.boardsByProject[project.ID]; len(boards) > 0 {
			state.Boards = cloneBoards(boards)
		}
		filter.Project = project.ID
		filter.Scope = model.ConversationScopeBoard
		state.Cards, err = filterCardsFromSnap(snap, filter)
		if err != nil {
			return model.State{}, err
		}
		state.Chats, err = filterCardsFromSnap(snap, CardFilter{
			Project: project.ID,
			Scope:   model.ConversationScopeChat,
			Query:   filter.Query,
			Runtime: filter.Runtime,
			Limit:   filter.Limit,
		})
		return state, err
	}

	projects, err := s.ListProjects()
	if err != nil {
		return model.State{}, err
	}
	state := model.State{StorePath: s.home.Root, Projects: projects, Boards: []model.Board{}, Cards: []model.Card{}, Chats: []model.Card{}}
	if len(projects) == 0 {
		if strings.TrimSpace(projectRef) != "" {
			_, err = s.ResolveProject(projectRef)
			return model.State{}, err
		}
		return state, nil
	}
	project, err := s.ResolveProject(projectRef)
	if err != nil && projectRef == "" {
		project = projects[0]
	} else if err != nil {
		return model.State{}, err
	}
	state.Project = &project
	state.Boards, err = s.ListBoards(project.ID)
	if err != nil {
		return model.State{}, err
	}
	filter.Project = project.ID
	filter.Scope = model.ConversationScopeBoard
	state.Cards, err = s.ListCards(filter)
	if err != nil {
		return model.State{}, err
	}
	state.Chats, err = s.ListCards(CardFilter{Project: project.ID, Scope: model.ConversationScopeChat, Query: filter.Query, Runtime: filter.Runtime, Limit: filter.Limit})
	return state, err
}

// GlobalState materializes the active workspace projection in one pass over
// each domain directory.
func (s *Store) GlobalState() (model.State, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.GlobalStateContext(ctx)
}

// GlobalStateContext captures a committed workspace revision under the writer
// lock. Conversation text never changes the metadata revision, so streamed
// turns reuse the cached projection.
func (s *Store) GlobalStateContext(ctx context.Context) (model.State, error) {
	if err := s.globalStateMu.LockContext(ctx); err != nil {
		return model.State{}, err
	}
	defer s.globalStateMu.Unlock()
	release, err := s.home.BeginWriteLockContext(ctx)
	if err != nil {
		return model.State{}, err
	}
	defer release()
	if err := s.home.RecoverMutation(); err != nil {
		return model.State{}, err
	}
	revision, err := s.currentDirectoryRevision()
	if err != nil {
		return model.State{}, err
	}
	if s.globalStateSnapshot != nil && s.globalStateRevision == revision {
		return cloneState(*s.globalStateSnapshot), nil
	}
	var snap *directorySnapshot
	s.dirMu.RLock()
	if s.dirSnap != nil && s.dirSnap.revision == revision {
		snap = s.dirSnap
	}
	s.dirMu.RUnlock()
	if snap == nil {
		snap, err = s.buildDirectorySnapshot(ctx, revision)
		if err != nil {
			return model.State{}, err
		}
		if err := ctx.Err(); err != nil {
			return model.State{}, err
		}
		s.dirMu.Lock()
		s.dirSnap = snap
		s.dirMu.Unlock()
	}
	globalPositions, err := s.globalPositionsFor(snap)
	if err != nil {
		return model.State{}, err
	}
	cached := stateFromDirectorySnapshot(s.home.Root, snap, globalPositions)
	s.globalStateSnapshot = &cached
	s.globalStateRevision = revision
	return cloneState(cached), nil
}

func stateFromDirectorySnapshot(storeRoot string, snap *directorySnapshot, globalPositions map[string]int64) model.State {
	result := model.State{
		StorePath: storeRoot,
		Projects:  make([]model.Project, 0, len(snap.activeProjects)),
		Boards:    []model.Board{},
		Cards:     []model.Card{},
		Chats:     []model.Card{},
	}
	for _, project := range snap.activeProjects {
		result.Projects = append(result.Projects, project)
		result.Boards = append(result.Boards, snap.boardsByProject[project.ID]...)
		for _, card := range snap.activeCardsByProject[project.ID] {
			if pos, ok := globalPositions[card.ID]; ok {
				card.Position = pos
			}
			result.Cards = append(result.Cards, card)
		}
		for _, chat := range snap.activeChatsByProject[project.ID] {
			if pos, ok := globalPositions[chat.ID]; ok {
				chat.Position = pos
			}
			result.Chats = append(result.Chats, chat)
		}
	}
	return result
}

func cloneState(value model.State) model.State {
	result := value
	result.Projects = cloneProjects(value.Projects)
	result.Boards = cloneBoards(value.Boards)
	result.Cards = cloneCards(value.Cards)
	result.Chats = cloneCards(value.Chats)
	if value.Project != nil {
		project := cloneProject(*value.Project)
		result.Project = &project
	}
	return result
}
