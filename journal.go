package main

import (
	"fmt"
	"log/slog"
	"os"
	"time"
)

// Crash recovery. A cycle writes the step it is in to the state file. If the
// process dies (kill -9, OOM, power loss, the machine restarting under it), the
// next one finds the journal, reports where the cycle died, and starts again
// from scratch. Starting again is a safe way to "resume": every step is
// idempotent, and the preflight first checks (and repairs) the package
// database that an interrupted dpkg/rpm run may have left inconsistent.

const (
	stepPreflight = "preflight"
	stepHooks     = "pre_update hook"
	stepRefresh   = "refresh"
	stepTasks     = "tasks"
	stepPlan      = "plan"
	stepUpgrade   = "upgrade"
	stepCleanup   = "cleanup"
	stepServices  = "services"
	stepHealth    = "health check"
	stepKernel    = "kernel"
	stepPost      = "finishing"
)

func (a *App) beginCycle(start time.Time) {
	a.record(func(s *State) {
		s.Cycle = &CycleJournal{Start: start, Step: "starting", StepSince: time.Now(), BootID: bootIDFn(), PID: os.Getpid()}
	})
}

func (a *App) step(name string) {
	slog.Debug("cycle step", "step", name)
	a.record(func(s *State) {
		if s.Cycle != nil {
			s.Cycle.Step, s.Cycle.StepSince = name, time.Now()
		}
	})
}

func (a *App) endCycle() {
	a.record(func(s *State) { s.Cycle = nil })
}

// recoverInterrupted is called with the run lock held: if a journal is still
// there, the cycle that wrote it is not running any more.
func (a *App) recoverInterrupted() {
	st, err := a.paths.loadState()
	if err != nil || st.Cycle == nil {
		return
	}
	j := *st.Cycle
	id := bootIDFn()
	bootChanged := id != "" && j.BootID != "" && j.BootID != id
	a.record(func(s *State) { s.Cycle = nil })

	if j.Step == stepKernel && bootChanged {
		slog.Info("the previous cycle ended with the restart it requested", "started", j.Start)
		return
	}
	how := "the autopkg process died (killed, crashed or out of memory)"
	if bootChanged {
		how = "the machine restarted (power loss, crash or a manual reboot)"
	}
	msg := fmt.Sprintf("the update cycle started %s was interrupted during step %q: %s. The next cycle starts from scratch; the package database is checked first",
		j.Start.Local().Format("2006-01-02 15:04"), j.Step, how)
	slog.Error("INTERRUPTED UPDATE CYCLE", "started", j.Start, "step", j.Step, "boot_changed", bootChanged)

	prevText := st.LastError
	a.record(func(s *State) {
		found := false
		for i := range s.History {
			if s.History[i].Start.Equal(j.Start) {
				s.History[i].Interrupted = true
				if s.History[i].OK {
					s.History[i].OK = false
					s.History[i].Error = truncate(msg, 600)
				}
				found = true
			}
		}
		if !found {
			s.History = append(s.History, HistoryEntry{Start: j.Start, End: time.Now(), OK: false, Interrupted: true, Error: truncate(msg, 600)})
			if len(s.History) > maxHistory {
				s.History = s.History[len(s.History)-maxHistory:]
			}
		}
		s.LastError = truncate(msg, 600)
		s.LastTransient = true // resume soon rather than after the full retry interval
		s.FailStreak++
	})
	if truncate(msg, 600) != prevText {
		a.notify("failure", msg)
	}
}
