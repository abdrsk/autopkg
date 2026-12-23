package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type Paths struct {
	StateDir  string
	StateFile string
	StateLock string // short-held, protects state.json read-modify-write
	RunLock   string // held for the whole of any package operation
	Boot      string
	VarDir    string // filesystem checked for free space before an update
}

func defaultPaths() Paths {
	dir := envOr("AUTOPKG_STATE_DIR", "/var/lib/autopkg")
	return Paths{
		StateDir:  dir,
		StateFile: filepath.Join(dir, "state.json"),
		StateLock: filepath.Join(dir, "state.lock"),
		RunLock:   envOr("AUTOPKG_RUN_LOCK", "/run/autopkg.lock"),
		Boot:      envOr("AUTOPKG_BOOT_DIR", "/boot"),
		VarDir:    envOr("AUTOPKG_VAR_DIR", "/var"),
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type Task struct {
	ID        int       `json:"id"`
	Action    string    `json:"action"` // install | remove
	Packages  []string  `json:"packages"`
	Added     time.Time `json:"added"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
	Failed    bool      `json:"failed,omitempty"`
}

type State struct {
	NextTaskID    int            `json:"next_task_id"`
	Tasks         []Task         `json:"tasks"`
	Held          []string       `json:"held,omitempty"` // holds we applied (apt)
	LastRun       time.Time      `json:"last_run"`
	LastSuccess   time.Time      `json:"last_success"`
	LastError     string         `json:"last_error,omitempty"`
	RebootPending bool           `json:"reboot_pending"`
	RebootReason  string         `json:"reboot_reason,omitempty"`
	LastReboot    time.Time      `json:"last_reboot"`
	StaleSince    time.Time      `json:"stale_since"`            // when a newer kernel than the running one was first seen
	BootID        string         `json:"boot_id"`                // identifies the boot we last looked at
	LastFullBoot  time.Time      `json:"last_full_boot"`         // last boot that went through firmware (not kexec)
	RestartMode   string         `json:"restart_mode,omitempty"` // "kexec" or "reboot": what WE triggered
	PausedUntil   time.Time      `json:"paused_until"`
	JitterNS      int64          `json:"jitter_ns"`
	RestartBootID string         `json:"restart_boot_id,omitempty"` // boot_id when we asked for the restart
	FailStreak    int            `json:"fail_streak"`               // consecutive failed cycles
	LastTransient bool           `json:"last_transient"`            // the last failure looked temporary (network, lock)
	Stuck         []Flagged      `json:"stuck,omitempty"`           // still upgradable after a successful upgrade
	Broken        []Flagged      `json:"broken,omitempty"`          // half-configured packages
	Quarantine    []Quarantined  `json:"quarantine,omitempty"`      // packages that refused to install, held back for a while
	RepoWarnings  []string       `json:"repo_warnings,omitempty"`   // metadata sources that could not be fetched
	Notices       []string       `json:"notices,omitempty"`         // other things for a human (e.g. .pacnew files to merge)
	LivepatchVia  string         `json:"livepatch_via,omitempty"`   // which source last applied live patches
	LivepatchAt   time.Time      `json:"livepatch_at"`
	Cycle         *CycleJournal  `json:"cycle,omitempty"` // the cycle in progress (crash recovery)
	History       []HistoryEntry `json:"history,omitempty"`
}

// Flagged is a package that needs a human's attention.
type Flagged struct {
	Name      string    `json:"name"`
	Reason    string    `json:"reason,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Cycles    int       `json:"cycles"`
	Notified  bool      `json:"notified,omitempty"`
}

// Quarantined is a package whose installation failed. It is held back (so it
// cannot block everything else) until RetryAt, then tried again.
type Quarantined struct {
	Name     string    `json:"name"`
	Reason   string    `json:"reason,omitempty"`
	Since    time.Time `json:"since"`
	RetryAt  time.Time `json:"retry_at"`
	Failures int       `json:"failures"`
}

const maxHistory = 30
const reasonInProgress = "restart in progress"

type HistoryEntry struct {
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	OK        bool      `json:"ok"`
	Error     string    `json:"error,omitempty"`
	Upgrades  int       `json:"upgrades"`
	Removals  int       `json:"removals"`
	Tasks     int       `json:"tasks"`
	Restarted []string  `json:"restarted,omitempty"`
	Kernel    string    `json:"kernel,omitempty"`
	// Changes is the update report: what actually changed on the machine,
	// from a before/after package snapshot ("~ name old -> new", "+ name new", "- name old").
	Changes      []string `json:"changes,omitempty"`
	ChangesTotal int      `json:"changes_total,omitempty"`
	Interrupted  bool     `json:"interrupted,omitempty"`
}

// CycleJournal records which step a running cycle is in, so that a cycle that
// dies (kill, crash, power loss) can be recognised and reported afterwards.
type CycleJournal struct {
	Start     time.Time `json:"start"`
	Step      string    `json:"step"`
	StepSince time.Time `json:"step_since"`
	BootID    string    `json:"boot_id"`
	PID       int       `json:"pid"`
	Manual    bool      `json:"manual,omitempty"`
}

func (s *State) paused(now time.Time) bool { return now.Before(s.PausedUntil) }

func (p Paths) loadState() (*State, error) {
	b, err := os.ReadFile(p.StateFile)
	if os.IsNotExist(err) {
		return &State{NextTaskID: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(b, s); err != nil {
		// A truncated or garbled state file must not stop patching for good:
		// keep it for inspection, shout, and start fresh.
		moved := fmt.Sprintf("%s.corrupt-%d", p.StateFile, time.Now().Unix())
		if rerr := os.Rename(p.StateFile, moved); rerr != nil {
			return nil, fmt.Errorf("%s is corrupt (%v) and cannot be moved aside: %v", p.StateFile, err, rerr)
		}
		pruneCorrupt(p.StateFile)
		slog.Error("STATE FILE WAS CORRUPT: moved aside and starting with a clean state (queue, pause and history are lost)",
			"moved_to", moved, "err", err)
		return &State{NextTaskID: 1}, nil
	}
	if s.NextTaskID < 1 {
		s.NextTaskID = 1
	}
	return s, nil
}

// withState runs fn on the current state under the state lock and saves it.
// Never call this while holding the state lock, and never hold it during
// package operations.
func (p Paths) withState(fn func(*State)) (*State, error) {
	if err := os.MkdirAll(p.StateDir, 0o700); err != nil {
		return nil, err
	}
	l, err := acquire(p.StateLock, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer l.release()
	s, err := p.loadState()
	if err != nil {
		return nil, err
	}
	fn(s)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(p.StateFile, b, 0o600); err != nil {
		return nil, err
	}
	return s, nil
}

// writeFileAtomic replaces path with data so that after a crash or power loss
// (we trigger reboots, after all) the file is either the old or the new
// content, never empty or half written: write, fsync, rename, fsync the dir.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// pruneCorrupt keeps only the three newest quarantined state files.
func pruneCorrupt(stateFile string) {
	files, _ := filepath.Glob(stateFile + ".corrupt-*")
	sort.Strings(files)
	for len(files) > 3 {
		os.Remove(files[0])
		files = files[1:]
	}
}

// sanitizeState repairs timestamps that cannot be right because the clock was
// wrong when they were written (a machine that booted believing it was 2030
// would otherwise postpone its updates, or refuse to restart, for years).
func sanitizeState(s *State, now time.Time) (changed bool) {
	if !clockSane(now) {
		return false
	}
	if inFuture(s.LastRun, now) {
		s.LastRun, changed = time.Time{}, true // "never ran": schedule soon
	}
	if inFuture(s.LastSuccess, now) {
		s.LastSuccess, changed = time.Time{}, true
	}
	if inFuture(s.LastReboot, now) {
		s.LastReboot, changed = time.Time{}, true // "unknown": must not look like a restart that just happened
	}
	for _, t := range []*time.Time{&s.StaleSince, &s.LastFullBoot} {
		if inFuture(*t, now) {
			*t, changed = now, true
		}
	}
	return changed
}
