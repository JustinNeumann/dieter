package kanban_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/store"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/kanban"
	"github.com/dbpprt/dieter/internal/store/replica"
	"github.com/dbpprt/dieter/internal/testkit"
)

func TestDirectoryCacheCorrectnessAndNoAliasing(t *testing.T) {
	t.Parallel()
	s := store.New(t.TempDir())
	defer s.Close()

	activeProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "Active", Path: testkit.ProjectDir(t), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		t.Fatal(err)
	}
	emptyProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "Empty", Path: testkit.ProjectDir(t), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		t.Fatal(err)
	}
	archivedProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "Archived", Path: testkit.ProjectDir(t), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		t.Fatal(err)
	}

	activeBoard, err := s.Kanban.InitialBoard(activeProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	archivedBoard, err := s.Kanban.InitialBoard(archivedProject.ID)
	if err != nil {
		t.Fatal(err)
	}

	c1, err := s.Kanban.CreateCard(kanban.CreateCardInput{Project: activeProject.ID, Board: activeBoard.ID, Title: "Live card"})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.Kanban.CreateCard(kanban.CreateCardInput{Project: activeProject.ID, Board: activeBoard.ID, Title: "Archived card"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.ArchiveCard(c2.ID, true); err != nil {
		t.Fatal(err)
	}
	chat, err := s.Kanban.CreateChat(kanban.CreateCardInput{Project: activeProject.ID, Title: "Live chat"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.CreateCard(kanban.CreateCardInput{Project: archivedProject.ID, Board: archivedBoard.ID, Title: "In archived project"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.ArchiveProject(archivedProject.ID, true); err != nil {
		t.Fatal(err)
	}

	// Warm directory cache and verify GlobalState, State, ListProjects, ListCards.
	global, err := s.Kanban.GlobalState()
	if err != nil {
		t.Fatal(err)
	}
	if len(global.Projects) != 2 || len(global.Cards) != 1 || global.Cards[0].ID != c1.ID || len(global.Chats) != 1 || global.Chats[0].ID != chat.ID {
		t.Fatalf("unexpected global state: projects=%d cards=%d chats=%d", len(global.Projects), len(global.Cards), len(global.Chats))
	}

	emptyState, err := s.Kanban.State(emptyProject.ID, kanban.CardFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if emptyState.Project == nil || emptyState.Project.ID != emptyProject.ID || len(emptyState.Cards) != 0 || len(emptyState.Chats) != 0 || len(emptyState.Projects) != 2 {
		t.Fatalf("unexpected empty project state: %+v", emptyState)
	}

	// Mutating returned slices/maps must never corrupt cached directory state.
	global.Projects[0].Name = "MUTATED"
	global.Projects[0].SharedBase["name"][0] = '!'
	global.Cards[0].Title = "MUTATED"
	global.Cards[0].SharedBase["title"][0] = '!'
	emptyState.Projects[0].Name = "MUTATED2"

	againGlobal, err := s.Kanban.GlobalState()
	if err != nil {
		t.Fatal(err)
	}
	if againGlobal.Projects[0].Name == "MUTATED" || againGlobal.Projects[0].SharedBase["name"][0] == '!' || againGlobal.Cards[0].Title == "MUTATED" || againGlobal.Cards[0].SharedBase["title"][0] == '!' {
		t.Fatalf("directory cache aliased caller mutation: %+v", againGlobal)
	}

	// Cross-instance write invalidates the directory cache immediately.
	external := store.New(s.Root)
	defer external.Close()
	c3, err := external.Kanban.CreateCard(kanban.CreateCardInput{Project: emptyProject.ID, Board: "", Title: "New in empty"})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := s.Kanban.ListCards(kanban.CardFilter{Project: emptyProject.ID})
	if err != nil || len(listed) != 1 || listed[0].ID != c3.ID {
		t.Fatalf("external create not visible through cache: %+v %v", listed, err)
	}

	// ArchiveDoneCards idle fast-path returns empty when no board has an auto-archive policy.
	if archived, err := s.Kanban.ArchiveDoneCards(time.Now().UTC()); err != nil || len(archived) != 0 {
		t.Fatalf("ArchiveDoneCards: %+v %v", archived, err)
	}
}

func seedArchivedHeavyStore(b *testing.B, archivedCount, activeCount int) (*store.Store, model.Project, model.Project, model.Board) {
	b.Helper()
	s := store.New(b.TempDir())
	b.Cleanup(func() { _ = s.Close() })

	activeProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "ActiveProject", Path: testkit.ProjectDir(b), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		b.Fatal(err)
	}
	emptyProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "EmptyProject", Path: testkit.ProjectDir(b), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		b.Fatal(err)
	}
	archivedProject, err := s.Kanban.CreateProject(kanban.CreateProjectInput{
		Name: "ArchivedHistory", Path: testkit.ProjectDir(b), InitialBoardName: "Main", InitialWorkflow: model.WorkflowReview,
	})
	if err != nil {
		b.Fatal(err)
	}
	activeBoard, err := s.Kanban.InitialBoard(activeProject.ID)
	if err != nil {
		b.Fatal(err)
	}
	archivedBoard, err := s.Kanban.InitialBoard(archivedProject.ID)
	if err != nil {
		b.Fatal(err)
	}

	identity, err := s.Replica.PeerIdentity()
	if err != nil {
		b.Fatal(err)
	}
	data, err := s.Replica.PeerData(identity.Account)
	if err != nil {
		b.Fatal(err)
	}
	data.State = replica.ClonePeerState(data.State)
	now := home.Timestamp()
	left := ""
	addItem := func(id, projectID, boardID, checkoutID string, archived bool) {
		next, orderErr := replica.OrderBetween(left, "")
		if orderErr != nil {
			b.Fatal(orderErr)
		}
		left = next
		card := model.Card{
			ID: id, ProjectID: projectID, BoardID: boardID, Scope: model.ConversationScopeBoard,
			OwnerDaemonID: identity.DaemonID, CheckoutID: checkoutID, Title: id, Lane: model.LaneDone,
			OrderKey: next, Archived: archived, CreatedAt: now, UpdatedAt: now, PhaseChangedAt: now,
		}
		fields := replica.PickFields(card, "item")
		fields["identity"] = replica.RawValue(map[string]any{
			"id": id, "projectId": projectID, "ownerDaemonId": identity.DaemonID,
			"checkoutId": checkoutID, "scope": "board", "createdAt": now,
		})
		fields["placement"] = replica.RawValue(map[string]any{
			"boardId": boardID, "lane": "done", "orderKey": next, "phaseChangedAt": now,
		})
		fields["summary"] = replica.RawValue(map[string]any{"runtime": "idle"})
		if applyErr := replica.ApplyFields(&data, identity, "item", id, nil, fields); applyErr != nil {
			b.Fatal(applyErr)
		}
	}
	for i := range archivedCount {
		addItem(fmt.Sprintf("c_arch_%05d", i), archivedProject.ID, archivedBoard.ID, archivedProject.Checkouts[0].ID, true)
	}
	for i := range activeCount {
		addItem(fmt.Sprintf("c_live_%05d", i), activeProject.ID, activeBoard.ID, activeProject.Checkouts[0].ID, false)
	}
	release, err := s.BeginWrite()
	if err != nil {
		b.Fatal(err)
	}
	saveErr := s.Replica.SavePeerData(identity.Account, data)
	release()
	if saveErr != nil {
		b.Fatal(saveErr)
	}
	if _, err := s.Kanban.ArchiveProject(archivedProject.ID, true); err != nil {
		b.Fatal(err)
	}
	return s, activeProject, emptyProject, activeBoard
}

func BenchmarkDirectoryReadsWithArchivedHistory(b *testing.B) {
	s, activeProject, emptyProject, activeBoard := seedArchivedHeavyStore(b, 1500, 100)
	// Warm the directory and replica caches once.
	if _, err := s.Kanban.GlobalState(); err != nil {
		b.Fatal(err)
	}

	b.Run("GlobalState_Warm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			state, err := s.Kanban.GlobalState()
			if err != nil || len(state.Cards) != 100 {
				b.Fatalf("cards=%d err=%v", len(state.Cards), err)
			}
		}
	})

	b.Run("State_ProjectList_Warm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			state, err := s.Kanban.State("", kanban.CardFilter{})
			if err != nil || len(state.Projects) != 2 {
				b.Fatalf("projects=%d err=%v", len(state.Projects), err)
			}
		}
	})

	b.Run("CardList_ActiveProject_Warm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cards, err := s.Kanban.ListCards(kanban.CardFilter{Project: activeProject.ID})
			if err != nil || len(cards) != 100 {
				b.Fatalf("cards=%d err=%v", len(cards), err)
			}
		}
	})

	b.Run("CardList_EmptyProject_Warm", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cards, err := s.Kanban.ListCards(kanban.CardFilter{Project: emptyProject.ID})
			if err != nil || len(cards) != 0 {
				b.Fatalf("cards=%d err=%v", len(cards), err)
			}
		}
	})

	b.Run("ArchiveDoneCards_Idle", func(b *testing.B) {
		now := time.Now().UTC()
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.Kanban.ArchiveDoneCards(now); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("State_AfterSingleCardUpdate", func(b *testing.B) {
		card, err := s.Kanban.CreateCard(kanban.CreateCardInput{Project: activeProject.ID, Board: activeBoard.ID, Title: "Hot card"})
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		i := 0
		for b.Loop() {
			i++
			b.StopTimer()
			if _, err := s.Kanban.RenameCard(card.ID, fmt.Sprintf("Hot card %d", i)); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			state, err := s.Kanban.State(activeProject.ID, kanban.CardFilter{})
			if err != nil || len(state.Cards) != 101 {
				b.Fatalf("cards=%d err=%v", len(state.Cards), err)
			}
		}
	})
}
