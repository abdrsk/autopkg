package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
	History       []HistoryEntry `json:"history,omitempty"`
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
		return nil, fmt.Errorf("%s is corrupt: %v", p.StateFile, err)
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
	tmp := p.StateFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, p.StateFile); err != nil {
		return nil, err
	}
	return s, nil
}
