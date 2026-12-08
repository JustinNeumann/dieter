package conversations

import (
	"errors"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/replica"
)

type orphanCheckRevision struct {
	changes  uint64
	metadata home.Revision
	replica  replica.Revision
}

func (s *Store) currentOrphanCheckRevision() (orphanCheckRevision, error) {
	changes, err := s.home.ChangeCount()
	if err != nil {
		return orphanCheckRevision{}, err
	}
	metadata, err := s.home.MetadataRevision()
	if err != nil {
		return orphanCheckRevision{}, err
	}
	repRev, err := s.replica.CurrentRevision()
	if err != nil {
		return orphanCheckRevision{}, err
	}
	return orphanCheckRevision{
		changes:  changes,
		metadata: metadata,
		replica:  repRev,
	}, nil
}

// OrphanedTurnCards returns durable turns that claim to be active but have no
// lease owned by a live Dieter process. Cold directory/status reads happen
// outside writer admission; only lease pruning and final candidate validation
// hold the central lock. An idle maintenance sweep must not block all messages.
func (s *Store) OrphanedTurnCards() ([]model.Card, error) {
	release, err := s.home.BeginWriteLock()
	if err != nil {
		return nil, err
	}
	activeLeases, err := s.leases.Active()
	release()
	if err != nil {
		return nil, err
	}
	var rev orphanCheckRevision
	var haveRev bool
	if len(activeLeases) == 0 && !s.home.SyncMutationPending() {
		if r, revErr := s.currentOrphanCheckRevision(); revErr == nil {
			rev, haveRev = r, true
			s.orphanMu.Lock()
			if s.orphanClean && s.orphanRev == rev {
				s.orphanMu.Unlock()
				return nil, nil
			}
			s.orphanMu.Unlock()
		}
	} else {
		s.orphanMu.Lock()
		s.orphanClean = false
		s.orphanMu.Unlock()
	}
	active := make(map[string]bool, len(activeLeases))
	for _, lease := range activeLeases {
		active[lease.CardID] = true
	}
	cards, err := s.kanban.ListAllCards(false)
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		if haveRev && !s.home.SyncMutationPending() {
			if after, revErr := s.currentOrphanCheckRevision(); revErr == nil && after == rev {
				s.orphanMu.Lock()
				s.orphanClean = true
				s.orphanRev = rev
				s.orphanMu.Unlock()
			}
		}
		return nil, nil
	}
	identity, err := s.replica.PeerIdentity()
	if err != nil {
		return nil, err
	}
	orphaned := make([]model.Card, 0)
	for _, card := range cards {
		if active[card.ID] || card.OwnerDaemonID != identity.DaemonID {
			continue
		}
		status, statusErr := s.Status(card.ID)
		if statusErr != nil {
			return nil, statusErr
		}
		if model.RuntimeHoldsTurn(card.Runtime) || status == "running" || status == "starting" {
			orphaned = append(orphaned, card)
		}
	}
	if len(orphaned) == 0 {
		if haveRev && !s.home.SyncMutationPending() {
			if after, revErr := s.currentOrphanCheckRevision(); revErr == nil && after == rev {
				s.orphanMu.Lock()
				s.orphanClean = true
				s.orphanRev = rev
				s.orphanMu.Unlock()
			}
		}
		return orphaned, nil
	}
	s.orphanMu.Lock()
	s.orphanClean = false
	s.orphanMu.Unlock()
	// A turn may have acquired a lease while the directory was being scanned.
	release, err = s.home.BeginWriteLock()
	if err != nil {
		return nil, err
	}
	defer release()
	activeLeases, err = s.leases.Active()
	if err != nil {
		return nil, err
	}
	active = make(map[string]bool, len(activeLeases))
	for _, lease := range activeLeases {
		active[lease.CardID] = true
	}
	verified := orphaned[:0]
	for _, card := range orphaned {
		if active[card.ID] {
			continue
		}
		current, err := s.kanban.ResolveCard(card.ID)
		if errors.Is(err, home.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		status, err := s.Status(card.ID)
		if err != nil {
			return nil, err
		}
		if model.RuntimeHoldsTurn(current.Runtime) || status == "running" || status == "starting" {
			verified = append(verified, current)
		}
	}
	return verified, nil
}
