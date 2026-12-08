package replica

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dbpprt/dieter/internal/platform/fault"
	"github.com/dbpprt/dieter/internal/platform/fsx"
	"github.com/dbpprt/dieter/internal/replication/crdt"
	"github.com/dbpprt/dieter/internal/replication/schema"
	"github.com/dbpprt/dieter/internal/store/home"
)

type PeerIdentity struct {
	Account  string `json:"account"`
	Subject  string `json:"subject"`
	DaemonID string `json:"daemonId"`
	Gateway  string `json:"gateway"`
	Actor    string `json:"actor"`
}
type peerProgress struct {
	LastSyncAt string `json:"lastSyncAt,omitempty"`
	LastPeerID string `json:"lastPeerId,omitempty"`
	LastRoute  string `json:"lastRoute,omitempty"`
}

type PeerData struct {
	view           *peerView
	sharedReadOnly bool
	Epoch          string              `json:"-"`
	Sequence       uint64              `json:"-"`
	EntityIDs      map[string][]string `json:"-"`
	KeysByPrefix   map[string][]string `json:"-"`
	ActiveItems    []string            `json:"-"`
	Membership     map[string][]string `json:"-"`
	crdt.State
	LastSyncAt string `json:"lastSyncAt,omitempty"`
	LastPeerID string `json:"lastPeerId,omitempty"`
	LastRoute  string `json:"lastRoute,omitempty"`
}

func (s *Store) peerPath(account string) string {
	return filepath.Join(s.home.Root, "peers", crdt.Revision(account)+".sqlite")
}

func sameFileInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (s *Store) PeerIdentity() (PeerIdentity, error) {
	path := filepath.Join(s.home.Root, "peers", "identity.json")
	info, err := os.Stat(path)
	if err != nil {
		s.identityMu.Lock()
		s.identityInfo = nil
		s.identityVal = PeerIdentity{}
		s.identityMu.Unlock()
		return PeerIdentity{}, err
	}
	s.identityMu.Lock()
	if sameFileInfo(s.identityInfo, info) {
		v := s.identityVal
		s.identityMu.Unlock()
		return v, nil
	}
	s.identityMu.Unlock()

	var v PeerIdentity
	if err := readPeerJSON(path, &v); err != nil {
		return PeerIdentity{}, err
	}
	if after, statErr := os.Stat(path); statErr == nil && sameFileInfo(info, after) {
		s.identityMu.Lock()
		s.identityInfo = info
		s.identityVal = v
		s.identityMu.Unlock()
	}
	return v, nil
}

// BindPeerAccount is called only after GetAccount succeeds through authenticated
// enrollment proof. A new account/enrollment gets an isolated actor and store.
func (s *Store) BindPeerAccount(account, subject, daemon, gateway string) (PeerIdentity, error) {
	release, err := s.home.BeginWriteLock()
	if err != nil {
		return PeerIdentity{}, err
	}
	defer release()
	old, err := s.PeerIdentity()
	if err == nil && old.Account == account && old.Subject == subject && old.DaemonID == daemon && old.Gateway == gateway {
		return old, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return PeerIdentity{}, err
	}
	next := PeerIdentity{account, subject, daemon, gateway, home.NewID("actor_")}
	if _, err = s.peerDatabase(account); err != nil {
		return next, err
	}
	if old.Account == "local" {
		// Adoption is paged. Persist its actor before the first page so an
		// interrupted retry generates identical owner versions, not siblings.
		marker := s.peerPath(account) + ".adoption"
		var pending PeerIdentity
		if e := readPeerJSON(marker, &pending); e == nil {
			if pending.Account != next.Account || pending.Subject != next.Subject || pending.DaemonID != next.DaemonID || pending.Gateway != next.Gateway || !crdt.ValidID(pending.Actor) {
				return next, fault.New(fault.Invalid, "unfinished peer adoption belongs to a different enrollment")
			}
			next = pending
		} else if !errors.Is(e, os.ErrNotExist) {
			return next, e
		} else if e = home.WriteJSON(marker, next); e != nil {
			return next, e
		}
		if err = s.adoptLocalReplica(old, next); err != nil {
			return next, err
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	err = fsx.WriteFile(filepath.Join(s.home.Root, "peers", "identity.json"), raw, 0o600)
	return next, err
}
func readPeerJSON(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, crdt.MaxStateBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > crdt.MaxStateBytes {
		return crdt.ErrCapacity
	}
	return json.Unmarshal(raw, v)
}
func (s *Store) PeerData(account string) (PeerData, error) {
	data, err := s.readPeerState(account)
	if err != nil {
		return data, err
	}
	var progress peerProgress
	if err = readPeerJSON(s.peerPath(account)+".status", &progress); err != nil && !errors.Is(err, os.ErrNotExist) {
		return data, err
	}
	if err == nil {
		data.LastSyncAt, data.LastPeerID, data.LastRoute = progress.LastSyncAt, progress.LastPeerID, progress.LastRoute
	}
	return data, nil
}

// SavePeerData commits the dirty records of data. Hold the writer lock.
func (s *Store) SavePeerData(account string, data PeerData) error {
	return s.WritePeerState(account, data)
}

// CheckPeerIdentity fails when the account binding changed since expected was
// read. Call it while holding the writer lock.
func (s *Store) CheckPeerIdentity(expected PeerIdentity) error {
	current, err := s.PeerIdentity()
	if err != nil {
		return err
	}
	if current != expected {
		return fault.New(fault.Invalid, "peer account changed")
	}
	return nil
}
func (s *Store) PutPeerRecord(identity PeerIdentity, kind, id, expected string, value []byte, deleted bool) (crdt.Record, error) {
	release, err := s.home.BeginWrite()
	if err != nil {
		return crdt.Record{}, err
	}
	defer release()
	if err = s.CheckPeerIdentity(identity); err != nil {
		return crdt.Record{}, err
	}
	data, err := s.OpenPeerView(identity.Account)
	data.State = ClonePeerState(data.State)
	if err != nil {
		return crdt.Record{}, err
	}
	if s.peerHooks.ValidateWrite != nil {
		if err := s.peerHooks.ValidateWrite(identity, data, kind, id, value, deleted); err != nil {
			return crdt.Record{}, err
		}
	}
	record, err := crdt.Put(data.Record(crdt.Key(kind, id)), kind, id, identity.Actor, expected, value, deleted)
	if err != nil {
		return record, err
	}
	if err = schema.Validate(record); err != nil {
		return record, err
	}
	data.Records[crdt.Key(kind, id)] = record
	data.Dirty[crdt.Key(kind, id)] = true
	if err = s.SavePeerData(identity.Account, data); err != nil {
		return crdt.Record{}, err
	}
	committed, err := s.OpenPeerView(identity.Account)
	if err != nil {
		return crdt.Record{}, err
	}
	record = committed.Record(crdt.Key(kind, id))
	return record, committed.Err()
}
func (s *Store) MergePeerRecords(identity PeerIdentity, records []crdt.Record) error {
	if len(records) > crdt.PageSize {
		return crdt.ErrCapacity
	}
	page, err := json.Marshal(records)
	if err != nil {
		return err
	}
	if len(page) > crdt.MaxPageBytes {
		return crdt.ErrCapacity
	}
	write, err := s.home.BeginConditionalWrite()
	if err != nil {
		return err
	}
	defer write.Finish()
	if err = s.CheckPeerIdentity(identity); err != nil {
		return err
	}
	data, err := s.OpenPeerView(identity.Account)
	data.State = ClonePeerState(data.State)
	if err != nil {
		return err
	}
	changed := false
	for _, record := range records {
		if err = schema.Validate(record); err != nil {
			return peerRecordFailure(record, "invalid_record", err)
		}
		key := crdt.Key(record.Kind, record.ID)
		if err = s.validatePeerDomainMerge(data, data.Record(key), record); err != nil {
			return peerRecordFailure(record, "invalid_provenance", err)
		}
		merged, e := crdt.Merge(data.Record(key), record)
		if e != nil {
			return peerRecordFailure(record, "causal_conflict", e)
		}
		if data.Record(key).Revision() != merged.Revision() {
			data.Records[key] = merged
			data.Dirty[key] = true
			changed = true
		}
	}
	// A page that merges nothing records no change.
	if !changed {
		return data.Err()
	}
	if err = write.Prepare(home.MetadataChange); err != nil {
		return err
	}
	return s.SavePeerData(identity.Account, data)
}
func (s *Store) PeerSynced(identity PeerIdentity, peer, route string) error {
	release, err := s.home.BeginWriteLock()
	if err != nil {
		return err
	}
	defer release()
	if err = s.CheckPeerIdentity(identity); err != nil {
		return err
	}
	// Progress is diagnostic, not replicated state. Updating it must not rewrite
	// an unchanged account snapshot (up to 32 MiB) on every idle sync round.
	progress := peerProgress{time.Now().UTC().Format(time.RFC3339Nano), peer, route}
	raw, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	return fsx.WriteFile(s.peerPath(identity.Account)+".status", raw, 0o600)
}

// ClonePeerState copies a state's records so a mutation can mark them dirty
// without touching the view's cache. Cached snapshots are immutable; writers
// replace only their own map.
func ClonePeerState(source crdt.State) crdt.State {
	records := make(map[string]crdt.Record, len(source.Records))
	for key, record := range source.Records {
		records[key] = record
	}
	return crdt.State{Records: records, Dirty: map[string]bool{}}
}

func recordArchived(r crdt.Record) bool {
	for _, v := range r.Versions {
		if bytes.Equal(v.Value, []byte("true")) {
			return true
		}
	}
	return false
}

func indexPeerData(data *PeerData) {
	data.EntityIDs = map[string][]string{}
	data.KeysByPrefix = map[string][]string{}
	data.Membership = map[string][]string{}
	data.ActiveItems = nil
	for key, record := range data.Records {
		entity, field := crdt.SplitField(record.ID)
		kf := record.Kind + "/" + field
		data.KeysByPrefix[kf] = append(data.KeysByPrefix[kf], key)
		if _, ok := crdt.Selected(record); !ok {
			continue
		}
		data.EntityIDs[kf] = append(data.EntityIDs[kf], entity)
		if record.Kind == "assignment" {
			card, _, _ := strings.Cut(entity, ".")
			data.Membership[card] = append(data.Membership[card], entity)
		}
	}
	for _, ids := range data.EntityIDs {
		sort.Strings(ids)
	}
	for _, keys := range data.KeysByPrefix {
		sort.Strings(keys)
	}
	for _, members := range data.Membership {
		sort.Strings(members)
	}
	if itemIDs := data.EntityIDs["item/identity"]; len(itemIDs) > 0 {
		active := make([]string, 0, len(itemIDs))
		for _, id := range itemIDs {
			if !recordArchived(data.Records[crdt.Key("item", id+".archived")]) {
				active = append(active, id)
			}
		}
		data.ActiveItems = active
	}
}

// PeerChangesAvailable coalesces committed changes into one pending wakeup for
// the serve-owned replication worker. Periodic rounds cover other processes.
func (s *Store) PeerChangesAvailable() <-chan struct{} {
	s.peerWakeOnce.Do(func() { s.peerWake = make(chan struct{}, 1) })
	return s.peerWake
}
func (s *Store) notifyPeerChanges() {
	s.PeerChangesAvailable()
	select {
	case s.peerWake <- struct{}{}:
	default:
	}
}

// PeerHooks connect the replica to the domain aggregates built on it. The
// composition root sets them once, before the store is used.
type Hooks struct {
	// ValidateWrite enforces domain ownership and immutability rules on a
	// generic record write (PutPeerRecord).
	ValidateWrite func(identity PeerIdentity, data PeerData, kind, id string, value []byte, deleted bool) error
	// AdoptRecord moves owner-local data of one adopted owner record, in walk
	// order, before the record's page is committed.
	AdoptRecord func(kind, entity string, old, next PeerIdentity) error
	// AdoptLocal moves owner-local data outside the replica after every record
	// was adopted.
	AdoptLocal func(old, next PeerIdentity) error
}

// SetPeerHooks installs the domain hooks. Call it before the store is used.
func (s *Store) SetHooks(hooks Hooks) { s.peerHooks = hooks }
