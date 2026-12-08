// Package workspaces holds the execution state a conversation owns on this
// machine: its workspace record (project checkout or managed worktree), Git
// operation records and logs, pull request state and change comments.
package workspaces

import (
	"os"
	"sync"

	"github.com/dbpprt/dieter/internal/model"
	"github.com/dbpprt/dieter/internal/store/home"
	"github.com/dbpprt/dieter/internal/store/kanban"
	"github.com/dbpprt/dieter/internal/store/leases"
)

const maxSummaryCacheEntries = 4096

type workspaceSummaryEntry struct {
	info  os.FileInfo
	value model.WorkspaceSummary
	used  uint64
}

type prSummaryEntry struct {
	info  os.FileInfo
	value model.PullRequestSummary
	used  uint64
}

// Store is the workspace aggregate of one DIETER_HOME.
type Store struct {
	home   *home.Dir
	kanban *kanban.Store
	leases *leases.Store

	summaryMu          sync.Mutex
	summaryClock       uint64
	workspaceSummaries map[string]workspaceSummaryEntry
	prSummaries        map[string]prSummaryEntry
}

// New returns the workspaces of dir; cards and projects resolve through board.
func New(dir *home.Dir, board *kanban.Store, turns *leases.Store) *Store {
	return &Store{home: dir, kanban: board, leases: turns}
}
