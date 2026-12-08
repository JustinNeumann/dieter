package conversations_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/store"
	"github.com/dbpprt/dieter/internal/store/conversations"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/kanban"
	"github.com/dbpprt/dieter/internal/store/replica"
	"github.com/dbpprt/dieter/internal/testkit"
)

func writeUsageSnapshot(t testing.TB, s *store.Store, cardID string, tokens int64) {
	t.Helper()
	dir := s.Conversations.Path(cardID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(map[string]any{
		"totalUsage": map[string]int64{
			"inputTokens":  tokens,
			"outputTokens": 0,
			"totalTokens":  tokens,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	conv := model.Conversation{
		ProjectionVersion: conversations.ProjectionVersion,
		CardID:            cardID,
		Status:            "idle",
		LastSeq:           1,
		Messages: []model.UIMessage{{
			ID:       "msg_" + cardID,
			Role:     "assistant",
			Metadata: meta,
		}},
	}
	raw, err := json.Marshal(conv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.ndjson"), []byte("{\"seq\":1,\"type\":\"status\",\"data\":\"idle\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTokenUsageCacheHandlesMoreThan512CardsWithoutThrashing(t *testing.T) {
	t.Parallel()
	s, project, board := testkit.BoardStore(t, model.WorkflowReview)
	defer s.Close()

	identity, err := s.Replica.PeerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.Replica.PeerData(identity.Account)
	if err != nil {
		t.Fatal(err)
	}
	data.State = replica.ClonePeerState(data.State)
	now := home.Timestamp()
	if err := os.MkdirAll(s.CardDir(), 0o700); err != nil {
		t.Fatal(err)
	}

	const count = 600
	for i := range count {
		id := fmt.Sprintf("c_usage_%04d", i)
		card := model.Card{
			ID: id, ProjectID: project.ID, BoardID: board.ID, Scope: model.ConversationScopeBoard,
			OwnerDaemonID: identity.DaemonID, CheckoutID: project.Checkouts[0].ID, Title: id,
			Lane: model.LaneDone, CreatedAt: now, UpdatedAt: now, PhaseChangedAt: now,
		}
		fields := replica.PickFields(card, "item")
		fields["identity"] = replica.RawValue(map[string]any{
			"id": id, "projectId": project.ID, "ownerDaemonId": identity.DaemonID,
			"checkoutId": card.CheckoutID, "scope": "board", "createdAt": now,
		})
		if applyErr := replica.ApplyFields(&data, identity, "item", id, nil, fields); applyErr != nil {
			t.Fatal(applyErr)
		}
		rawCard, marshalErr := home.MarshalMarkdown(card, "")
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(filepath.Join(s.CardDir(), id+".md"), rawCard, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		writeUsageSnapshot(t, s, id, int64(i+1))
	}
	release, err := s.BeginWrite()
	if err != nil {
		t.Fatal(err)
	}
	saveErr := s.Replica.SavePeerData(identity.Account, data)
	release()
	if saveErr != nil {
		t.Fatal(saveErr)
	}

	// First pass populates the LRU cache (>512 cards previously wiped the whole map).
	for i := range count {
		usage := s.Conversations.TokenUsage(fmt.Sprintf("c_usage_%04d", i))
		if usage == nil || usage.TotalTokens != int64(i+1) {
			t.Fatalf("cold usage[%d]=%+v", i, usage)
		}
	}
	before := s.Conversations.ProjectionCacheClock()
	// Second pass must hit the usage cache for all 600 cards without reloading conversations.
	for i := range count {
		usage := s.Conversations.TokenUsage(fmt.Sprintf("c_usage_%04d", i))
		if usage == nil || usage.TotalTokens != int64(i+1) {
			t.Fatalf("warm usage[%d]=%+v", i, usage)
		}
	}
	if after := s.Conversations.ProjectionCacheClock(); after != before {
		t.Fatalf("usage cache thrashed across %d cards: projection clock %d -> %d", count, before, after)
	}
}

func TestRecoverCardMergesAvoidsHooksAndDetectsDirectWrites(t *testing.T) {
	t.Parallel()
	s, source, target := mergeFixture(t)
	defer s.Close()

	var usageCalls atomic.Int32
	s.Kanban.SetHooks(kanban.Hooks{
		WorkspaceSummary:   s.Workspaces.WorkspaceSummary,
		PullRequestSummary: s.Workspaces.PullRequestSummary,
		TokenUsage: func(cardID string) *model.TokenUsage {
			usageCalls.Add(1)
			return s.Conversations.TokenUsage(cardID)
		},
	})

	// Idle recovery passes should never invoke TokenUsage hooks and should cache.
	for range 3 {
		targets, err := s.Conversations.RecoverCardMerges()
		if err != nil || len(targets) != 0 {
			t.Fatalf("idle RecoverCardMerges: targets=%v err=%v", targets, err)
		}
	}
	if usageCalls.Load() != 0 {
		t.Fatalf("RecoverCardMerges invoked TokenUsage %d times, want 0", usageCalls.Load())
	}

	// Writing a pending merge directly via WriteCard (without BeginWrite) must
	// invalidate the idle merge check cache and finish delivery.
	source.MergedIntoCardID, source.MergePending = target.ID, true
	source.MergeParts = []model.UIMessagePart{{Type: "text", Text: source.InitialPrompt}}
	if err := s.Kanban.WriteCard(source); err != nil {
		t.Fatal(err)
	}
	targets, err := s.Conversations.RecoverCardMerges()
	if err != nil || len(targets) != 1 || targets[0] != target.ID {
		t.Fatalf("pending merge recovery: targets=%v err=%v", targets, err)
	}
	hasQueue, err := s.Conversations.HasQueuedMessages(target.ID)
	if err != nil || !hasQueue {
		t.Fatalf("HasQueuedMessages after merge=%v err=%v, want true", hasQueue, err)
	}

	// Clearing the queue updates HasQueuedMessages without reloading transcripts on idle checks.
	conv, err := s.Conversations.Get(target.ID)
	if err != nil || len(conv.Queue) != 1 {
		t.Fatalf("target queue=%+v err=%v", conv.Queue, err)
	}
	if _, _, err := s.Conversations.RemoveQueuedMessage(target.ID, conv.Queue[0].ID); err != nil {
		t.Fatal(err)
	}
	hasQueue, err = s.Conversations.HasQueuedMessages(target.ID)
	if err != nil || hasQueue {
		t.Fatalf("HasQueuedMessages after dequeue=%v err=%v, want false", hasQueue, err)
	}
	before := s.Conversations.ProjectionCacheClock()
	for range 5 {
		hasQueue, err = s.Conversations.HasQueuedMessages(target.ID)
		if err != nil || hasQueue {
			t.Fatalf("cached HasQueuedMessages=%v err=%v", hasQueue, err)
		}
	}
	if after := s.Conversations.ProjectionCacheClock(); after != before {
		t.Fatalf("HasQueuedMessages reloaded transcript cache: %d -> %d", before, after)
	}
}

func TestOrphanedTurnCardsIdleFastPathAndInvalidation(t *testing.T) {
	t.Parallel()
	s, project, board := testkit.BoardStore(t, model.WorkflowReview)
	defer s.Close()
	card, err := s.Kanban.CreateCard(kanban.CreateCardInput{Project: project.ID, Board: board.ID, Title: "Orphan check", Prompt: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	// First clean scan warms idle cache; subsequent scans must stay clean.
	for range 3 {
		orphans, err := s.Conversations.OrphanedTurnCards()
		if err != nil || len(orphans) != 0 {
			t.Fatalf("idle orphans=%+v err=%v", orphans, err)
		}
	}

	// Starting a turn without a lease (simulating crash) must invalidate immediately.
	if _, err := s.Conversations.StartTurn(card.ID, "turn_1", "user_1", "Run"); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.Conversations.OrphanedTurnCards()
	if err != nil || len(orphans) != 1 || orphans[0].ID != card.ID {
		t.Fatalf("expected detected orphan, got %+v err=%v", orphans, err)
	}
}

func BenchmarkMaintenanceTicksWithArchivedHistory(b *testing.B) {
	s, project, board := testkit.BoardStore(b, model.WorkflowReview)
	b.Cleanup(func() { _ = s.Close() })
	for i := range 200 {
		card, err := s.Kanban.CreateCard(kanban.CreateCardInput{
			Project: project.ID, Board: board.ID, Title: fmt.Sprintf("Archived %d", i),
		})
		if err != nil {
			b.Fatal(err)
		}
		writeUsageSnapshot(b, s, card.ID, int64(i+1))
		if _, err := s.Kanban.ArchiveCard(card.ID, true); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 20 {
		card, err := s.Kanban.CreateCard(kanban.CreateCardInput{
			Project: project.ID, Board: board.ID, Title: fmt.Sprintf("Active %d", i),
		})
		if err != nil {
			b.Fatal(err)
		}
		writeUsageSnapshot(b, s, card.ID, int64(i+1))
	}

	// Warm caches once before measuring steady-state idle 10s maintenance ticks.
	if _, err := s.Conversations.RecoverCardMerges(); err != nil {
		b.Fatal(err)
	}
	if _, err := s.Conversations.OrphanedTurnCards(); err != nil {
		b.Fatal(err)
	}

	b.Run("RecoverCardMerges_Idle", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.Conversations.RecoverCardMerges(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("OrphanedTurnCards_Idle", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := s.Conversations.OrphanedTurnCards(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
