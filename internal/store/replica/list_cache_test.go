package replica_test

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/replication/crdt"
	"github.com/dbpprt/dieter/internal/store"
	"github.com/dbpprt/dieter/internal/store/kanban"
	"github.com/dbpprt/dieter/internal/store/replica"
	"github.com/dbpprt/dieter/internal/testkit"
)

func TestListSnapshotCachesAndAppliesIncrementalDeltas(t *testing.T) {
	t.Parallel()
	s, project, board := testkit.BoardStore(t, model.WorkflowReview)
	board, err := s.Kanban.CreateBoardLabel(board.ID, "Urgent", "#ff0000")
	if err != nil {
		t.Fatal(err)
	}
	labelID := board.Labels[0].ID

	var cards []model.Card
	for i := range 6 {
		card, createErr := s.Kanban.CreateCard(kanban.CreateCardInput{
			Project: project.ID, Board: board.ID, Title: fmt.Sprintf("card-%d", i),
			LabelIDs: []string{labelID},
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		cards = append(cards, card)
	}

	// First ListSnapshot performs a cold load; repeated calls must be O(1) cache hits.
	_, snap1, err := s.Replica.ListSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap1.Close()
	hits0, deltas0, loads0 := s.Replica.ListCacheStats()
	if loads0 != 1 {
		t.Fatalf("initial loads=%d, want 1", loads0)
	}
	for range 5 {
		_, snap, snapErr := s.Replica.ListSnapshot()
		if snapErr != nil {
			t.Fatal(snapErr)
		}
		if !snap.InMemory() {
			snap.Close()
			t.Fatal("cached ListSnapshot was not in memory")
		}
		snap.Close()
	}
	hits1, deltas1, loads1 := s.Replica.ListCacheStats()
	if loads1 != loads0 || deltas1 != deltas0 || hits1 != hits0+5 {
		t.Fatalf("expected 5 hits without reloads: hits=%d->%d deltas=%d->%d loads=%d->%d", hits0, hits1, deltas0, deltas1, loads0, loads1)
	}

	assertMatchesCold := func(step string) {
		t.Helper()
		_, cached, err := s.Replica.ListSnapshot()
		if err != nil {
			t.Fatalf("%s: cached ListSnapshot: %v", step, err)
		}
		defer cached.Close()
		coldStore := store.New(s.Root)
		defer coldStore.Close()
		_, cold, err := coldStore.Replica.ListSnapshot()
		if err != nil {
			t.Fatalf("%s: cold ListSnapshot: %v", step, err)
		}
		defer cold.Close()

		if !reflect.DeepEqual(replica.ActiveItemIDs(cached), replica.ActiveItemIDs(cold)) {
			t.Fatalf("%s: ActiveItemIDs mismatch: cached=%v cold=%v", step, replica.ActiveItemIDs(cached), replica.ActiveItemIDs(cold))
		}
		for _, kind := range []string{"project", "board", "label", "item", "checkout"} {
			field := "identity"
			if kind == "checkout" {
				field = "registration"
			}
			got := replica.EntityIDs(cached, kind, field)
			want := replica.EntityIDs(cold, kind, field)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: EntityIDs(%s) mismatch: cached=%v cold=%v", step, kind, got, want)
			}
		}
		for _, c := range cards {
			if !reflect.DeepEqual(cached.AssignmentIDs(c.ID), cold.AssignmentIDs(c.ID)) {
				t.Fatalf("%s: AssignmentIDs(%s) mismatch: cached=%v cold=%v", step, c.ID, cached.AssignmentIDs(c.ID), cold.AssignmentIDs(c.ID))
			}
			if got, _, _ := kanban.SharedCard(cached, c.ID, model.Card{}); got.ID != c.ID {
				t.Fatalf("%s: missing SharedCard(%s)", step, c.ID)
			} else if want, _, _ := kanban.SharedCard(cold, c.ID, model.Card{}); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: SharedCard(%s) mismatch:\ngot:  %+v\nwant: %+v", step, c.ID, got, want)
			}
		}
		var cachedKeys, coldKeys []string
		_ = cached.EachMatching("item/", ".archived", func(r crdt.Record) error {
			cachedKeys = append(cachedKeys, crdt.Key(r.Kind, r.ID))
			return nil
		})
		_ = cold.EachMatching("item/", ".archived", func(r crdt.Record) error {
			coldKeys = append(coldKeys, crdt.Key(r.Kind, r.ID))
			return nil
		})
		if !slices.Equal(cachedKeys, coldKeys) {
			t.Fatalf("%s: EachMatching mismatch: cached=%v cold=%v", step, cachedKeys, coldKeys)
		}
	}

	// Archive two cards, unarchive one, remove a label, rename another: every
	// mutation should apply incrementally without a full reload.
	if _, err := s.Kanban.ArchiveCard(cards[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.ArchiveCard(cards[1].ID, true); err != nil {
		t.Fatal(err)
	}
	assertMatchesCold("after archiving two cards")

	if _, err := s.Kanban.ArchiveCard(cards[0].ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.SetCardLabels(cards[2].ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Kanban.RenameCard(cards[3].ID, "renamed-card-3"); err != nil {
		t.Fatal(err)
	}
	assertMatchesCold("after unarchive, label removal, and rename")

	// Cross-process / separate Store instance write must also be reflected via delta.
	external := store.New(s.Root)
	defer external.Close()
	if _, err := external.Kanban.ArchiveCard(cards[4].ID, true); err != nil {
		t.Fatal(err)
	}
	assertMatchesCold("after external store archive")

	_, deltas2, loads2 := s.Replica.ListCacheStats()
	if loads2 != loads0 || deltas2 <= deltas1 {
		t.Fatalf("expected incremental delta updates without full reloads: loads=%d->%d deltas=%d->%d", loads0, loads2, deltas1, deltas2)
	}
}
