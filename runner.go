package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
)

// Runner executes external commands. Commands are always run by absolute path
// with a scrubbed environment, never through a shell.
type Runner interface {
	// Run streams output to our stdout/stderr (i.e. the journal). Honors dry-run.
	Run(ctx context.Context, env []string, name string, args ...string) error
	// Capture is for read-only queries; it runs even in dry-run mode.
	// A non-zero exit is reported via the int, not as an error.
	Capture(ctx context.Context, name string, args ...string) (string, int, error)
}

type execRunner struct{ dry bool }

func baseEnv() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/root", "AUTOPKG_ACTIVE=1"}
}

func (r execRunner) Run(ctx context.Context, env []string, name string, args ...string) error {
	line := name + " " + strings.Join(args, " ")
	if r.dry {
		slog.Info("dry-run: would run", "cmd", line)
		return nil
	}
	slog.Info("running", "cmd", line)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(baseEnv(), env...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r execRunner) Capture(ctx context.Context, name string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = baseEnv()
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return out.String(), ee.ExitCode(), nil
	}
	if err != nil {
		return "", -1, err
	}
	return out.String(), 0, nil
}
