package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Runner executes external commands. Commands are always run by absolute path
// with a scrubbed environment, never through a shell.
type Runner interface {
	// Run streams output to our stdout (i.e. the journal) and keeps the tail of
	// it. Honors dry-run. A failure is a *CmdError carrying that tail.
	Run(ctx context.Context, env []string, name string, args ...string) error
	// Capture is for read-only queries; it runs even in dry-run mode.
	// A non-zero exit is reported via the int, not as an error.
	Capture(ctx context.Context, name string, args ...string) (string, int, error)
	// LastTail returns the tail of the output of the most recent Run.
	LastTail() string
}

// CmdError is a failed command together with the end of its output, which is
// what explains the failure (and names the packages that caused it).
type CmdError struct {
	Cmd  string
	Err  error
	Tail string
}

func (e *CmdError) Error() string {
	s := e.Cmd + ": " + e.Err.Error()
	if sum := summarizeOutput(e.Tail); sum != "" {
		s += "\n" + sum
	}
	return s
}
func (e *CmdError) Unwrap() error { return e.Err }

var interestingRe = regexp.MustCompile(`^(E:|Err:|W: Failed|dpkg: error|Error|error:|Errors were encountered|Errors occurred|Failed|Problem|Package .* is not available| installed .*returned error|:: .*(breaks dependency|unable to satisfy)|\S+: \S.* exists in filesystem)`)

// summarizeOutput keeps the few lines of command output that explain a
// failure. They are stable between runs, so identical failures compare equal.
func summarizeOutput(tail string) string {
	var keep []string
	lines := strings.Split(strings.ReplaceAll(tail, "\r", ""), "\n")
	inList := false
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "Errors were encountered while processing"):
			inList = true
			keep = append(keep, l)
		case inList && strings.HasPrefix(l, " "):
			keep = append(keep, l)
		case interestingRe.MatchString(l):
			inList = false
			keep = append(keep, l)
		default:
			inList = false
		}
	}
	if len(keep) == 0 {
		start := len(lines) - 4
		if start < 0 {
			start = 0
		}
		keep = lines[start:]
	}
	if len(keep) > 10 {
		keep = keep[len(keep)-10:]
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

// outputTail returns the output of a failed command, for parsing.
func outputTail(err error) string {
	var ce *CmdError
	if errors.As(err, &ce) {
		return ce.Tail
	}
	return ""
}

type execRunner struct {
	dry  bool
	last string
}

func baseEnv() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/root", "AUTOPKG_ACTIVE=1"}
}

// tailWriter forwards output and remembers the last chunk of it. It NEVER
// reports a write error: if our own stdout is a closed pipe (`autopkg update |
// head`), the package manager must not die of SIGPIPE half way through dpkg.
type tailWriter struct {
	mu  sync.Mutex
	out io.Writer
	buf []byte
}

const tailMax = 48 << 10

func (w *tailWriter) Write(p []byte) (int, error) {
	if w.out != nil {
		_, _ = w.out.Write(p)
	}
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > tailMax {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-tailMax:]...)
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.ToValidUTF8(string(w.buf), "?")
}

// prepare makes the child its own process group, so a terminal Ctrl-C reaches
// only autopkg (which finishes the current operation) and not dpkg; kills the
// whole group on cancellation; and stops a daemonised grandchild that inherited
// our pipes from hanging Wait forever.
var waitDelay = 20 * time.Second

func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
}

func (r *execRunner) Run(ctx context.Context, env []string, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	if r.dry {
		slog.Info("dry-run: would run", "cmd", line)
		r.last = ""
		return nil
	}
	slog.Info("running", "cmd", line)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(baseEnv(), env...)
	w := &tailWriter{out: os.Stdout}
	cmd.Stdout, cmd.Stderr = w, w
	prepare(cmd)
	err := cmd.Run()
	r.last = w.String()
	if err != nil {
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		return &CmdError{Cmd: line, Err: err, Tail: r.last}
	}
	return nil
}

func (r *execRunner) LastTail() string { return r.last }

func (r *execRunner) Capture(ctx context.Context, name string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = baseEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	prepare(cmd)
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return strings.ToValidUTF8(out.String(), "?"), ee.ExitCode(), nil
	}
	if err != nil {
		return "", -1, err
	}
	return strings.ToValidUTF8(out.String(), "?"), 0, nil
}
