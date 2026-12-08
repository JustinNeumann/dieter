package replica

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dbpprt/dieter/internal/platform/fault"
	"github.com/dbpprt/dieter/internal/replication/crdt"
)

const listSnapshotMaxDelta = 1024

// Revision identifies the committed peer replica state of a DIETER_HOME.
type Revision struct {
	Account  string
	DaemonID string
	Epoch    string
	Sequence uint64
}

// CurrentRevision returns the replica's current identity and SQLite sequence
// without scanning any peer records.
func (s *Store) CurrentRevision() (Revision, error) {
	identity, err := s.PeerIdentity()
	if errors.Is(err, os.ErrNotExist) {
		return Revision{}, nil
	}
	if err != nil {
		return Revision{}, err
	}
	rev := Revision{Account: identity.Account, DaemonID: identity.DaemonID}
	db, err := s.existingPeerReadDatabase(identity.Account)
	if errors.Is(err, os.ErrNotExist) {
		return rev, nil
	}
	if err != nil {
		return Revision{}, err
	}
	err = db.QueryRow("SELECT epoch,sequence FROM peer_metadata WHERE id=1").Scan(&rev.Epoch, &rev.Sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return rev, nil
	}
	return rev, err
}

// listSnapshotCache keeps one immutable indexed materialization of the account
// replica across ListSnapshot calls. Unchanged reads return immediately after
// verifying (epoch, sequence); small writes apply an indexed SQLite delta over
// peer_records(sequence) instead of rescanning every record.
type listSnapshotCache struct {
	mu       sync.Mutex
	account  string
	epoch    string
	sequence uint64
	state    PeerData

	hits   uint64
	deltas uint64
	loads  uint64
}

func (c *listSnapshotCache) clear() {
	c.mu.Lock()
	c.account, c.epoch, c.sequence = "", "", 0
	c.state = PeerData{}
	c.mu.Unlock()
}

func (s *Store) cachedListSnapshot(account string, maxBytes int64) (PeerData, bool, error) {
	if maxBytes <= 0 {
		return PeerData{}, false, nil
	}
	if _, err := s.peerDatabase(account); err != nil {
		return PeerData{}, false, err
	}
	db, err := s.peerReadDatabase(account)
	if err != nil {
		return PeerData{}, false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PeerData{}, false, err
	}
	defer tx.Rollback()

	var epoch string
	var seq uint64
	var recordBytes int64
	if err := tx.QueryRow("SELECT epoch,sequence,record_bytes FROM peer_metadata WHERE id=1").Scan(&epoch, &seq, &recordBytes); err != nil {
		return PeerData{}, false, err
	}
	if recordBytes > maxBytes {
		return PeerData{}, false, nil
	}

	s.listCache.mu.Lock()
	defer s.listCache.mu.Unlock()

	if s.listCache.account == account && s.listCache.epoch == epoch && s.listCache.sequence == seq && s.listCache.state.Records != nil {
		s.listCache.hits++
		return s.listCache.state, true, nil
	}

	if s.listCache.account == account && s.listCache.epoch == epoch && seq > s.listCache.sequence && seq-s.listCache.sequence <= listSnapshotMaxDelta && s.listCache.state.Records != nil {
		delta, err := readPeerDelta(tx, s.listCache.sequence, seq)
		if err != nil {
			return PeerData{}, false, err
		}
		next := applyListDelta(s.listCache.state, epoch, seq, delta)
		s.listCache.sequence = seq
		s.listCache.state = next
		s.listCache.deltas++
		return next, true, nil
	}

	records, err := readAllPeerRecords(tx)
	if err != nil {
		return PeerData{}, false, err
	}
	next := PeerData{
		State:          crdt.State{Records: records},
		Epoch:          epoch,
		Sequence:       seq,
		sharedReadOnly: true,
	}
	indexPeerData(&next)
	// Never regress the shared cache to an older sequence read by a concurrent snapshot.
	if s.listCache.account != account || s.listCache.epoch != epoch || seq > s.listCache.sequence || s.listCache.state.Records == nil {
		s.listCache.account = account
		s.listCache.epoch = epoch
		s.listCache.sequence = seq
		s.listCache.state = next
	}
	s.listCache.loads++
	return next, true, nil
}

func readAllPeerRecords(tx *sql.Tx) (map[string]crdt.Record, error) {
	rows, err := tx.Query("SELECT key,value FROM peer_records ORDER BY key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := map[string]crdt.Record{}
	for rows.Next() {
		var key string
		var raw []byte
		if err = rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		r, err := decodePeerRecord(raw)
		if err != nil {
			return nil, err
		}
		if key != crdt.Key(r.Kind, r.ID) {
			return nil, fault.New(fault.Invalid, "invalid peer record key")
		}
		records[key] = r
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func readPeerDelta(tx *sql.Tx, afterSeq, upToSeq uint64) (map[string]crdt.Record, error) {
	rows, err := tx.Query("SELECT key,value FROM peer_records WHERE sequence>? AND sequence<=? ORDER BY sequence", afterSeq, upToSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	delta := map[string]crdt.Record{}
	for rows.Next() {
		var key string
		var raw []byte
		if err = rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		r, err := decodePeerRecord(raw)
		if err != nil {
			return nil, err
		}
		if key != crdt.Key(r.Kind, r.ID) {
			return nil, fault.New(fault.Invalid, "invalid peer record key")
		}
		delta[key] = r
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return delta, nil
}

// applyListDelta creates a new immutable indexed PeerData from prev by applying
// delta. Only slices whose membership changes are cloned; prev remains
// completely unmodified for concurrent readers.
func applyListDelta(prev PeerData, epoch string, seq uint64, delta map[string]crdt.Record) PeerData {
	records := maps.Clone(prev.Records)
	entityIDs := maps.Clone(prev.EntityIDs)
	keysByPrefix := maps.Clone(prev.KeysByPrefix)
	membership := maps.Clone(prev.Membership)
	activeItems := prev.ActiveItems

	clonedEntity := map[string]bool{}
	clonedPrefix := map[string]bool{}
	clonedMember := map[string]bool{}
	clonedActive := false

	affectedItems := map[string]struct{}{}

	for key, rec := range delta {
		oldRec, existed := prev.Records[key]
		records[key] = rec

		entity, field := crdt.SplitField(rec.ID)
		kf := rec.Kind + "/" + field

		if !existed {
			if !clonedPrefix[kf] {
				keysByPrefix[kf] = slices.Clone(keysByPrefix[kf])
				clonedPrefix[kf] = true
			}
			keysByPrefix[kf] = insertSortedUnique(keysByPrefix[kf], key)
		}

		_, wasSelected := crdt.Selected(oldRec)
		_, isSelected := crdt.Selected(rec)
		if wasSelected != isSelected {
			if !clonedEntity[kf] {
				entityIDs[kf] = slices.Clone(entityIDs[kf])
				clonedEntity[kf] = true
			}
			if isSelected {
				entityIDs[kf] = insertSortedUnique(entityIDs[kf], entity)
			} else {
				entityIDs[kf] = removeSorted(entityIDs[kf], entity)
			}
			if rec.Kind == "assignment" {
				card, _, _ := strings.Cut(entity, ".")
				if !clonedMember[card] {
					membership[card] = slices.Clone(membership[card])
					clonedMember[card] = true
				}
				if isSelected {
					membership[card] = insertSortedUnique(membership[card], entity)
				} else {
					membership[card] = removeSorted(membership[card], entity)
				}
			}
		}

		if rec.Kind == "item" && (field == "identity" || field == "archived") {
			affectedItems[entity] = struct{}{}
		}
	}

	for id := range affectedItems {
		idKey := crdt.Key("item", id+".identity")
		archKey := crdt.Key("item", id+".archived")
		_, prevIdent := crdt.Selected(prev.Records[idKey])
		wasActive := prevIdent && !recordArchived(prev.Records[archKey])
		_, nextIdent := crdt.Selected(records[idKey])
		isActive := nextIdent && !recordArchived(records[archKey])
		if wasActive != isActive {
			if !clonedActive {
				activeItems = slices.Clone(activeItems)
				clonedActive = true
			}
			if isActive {
				activeItems = insertSortedUnique(activeItems, id)
			} else {
				activeItems = removeSorted(activeItems, id)
			}
		}
	}

	return PeerData{
		State:          crdt.State{Records: records},
		Epoch:          epoch,
		Sequence:       seq,
		EntityIDs:      entityIDs,
		KeysByPrefix:   keysByPrefix,
		ActiveItems:    activeItems,
		Membership:     membership,
		sharedReadOnly: true,
	}
}

func insertSortedUnique(values []string, target string) []string {
	idx := sort.SearchStrings(values, target)
	if idx < len(values) && values[idx] == target {
		return values
	}
	values = append(values, "")
	copy(values[idx+1:], values[idx:])
	values[idx] = target
	return values
}

func removeSorted(values []string, target string) []string {
	idx := sort.SearchStrings(values, target)
	if idx >= len(values) || values[idx] != target {
		return values
	}
	return append(values[:idx], values[idx+1:]...)
}
