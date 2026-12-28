package docker

import (
	"io"
	"os"
	"os/exec"
)

func compose(stackDir string, args ...string) error {
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	cmd.Dir = stackDir
	cmd.Env = append(cmd.Environ(), "COMPOSE_PROGRESS="+composeProgress(isTerminal(os.Stdout), isTerminal(os.Stderr)))
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	var tail tailBuffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &tail)
	if err := cmd.Run(); err != nil {
		return composeError{err, string(tail)}
	}
	return nil
}

// composeProgress is the COMPOSE_PROGRESS a command runs with. Compose picks
// its live display by looking for a terminal on its stderr, which is now the
// pipe that captures it, so proximo looks in its place. An explicit choice
// wins, and Compose refuses "tty" when ANSI is disabled. A PROXIMO_SRC build
// draws on stdout: "tty" fails there without a terminal, and overrides
// BUILDKIT_PROGRESS.
func composeProgress(stdoutTerminal, stderrTerminal bool) string {
	progress := os.Getenv("COMPOSE_PROGRESS")
	if !stderrTerminal || (progress != "" && progress != "auto") || os.Getenv("COMPOSE_ANSI") == "never" {
		return progress
	}
	if os.Getenv("PROXIMO_SRC") != "" && (!stdoutTerminal || os.Getenv("BUILDKIT_PROGRESS") != "") {
		return progress
	}
	return "tty"
}

// isTerminal reports whether f is a terminal. The null device is a character
// device too, and a build told to draw on it fails.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// tailBuffer keeps the last stderrTail bytes written to it.
type tailBuffer []byte

const stderrTail = 8 << 10

func (b *tailBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	if over := len(*b) - stderrTail; over > 0 {
		*b = append((*b)[:0], (*b)[over:]...)
	}
	return len(p), nil
}

// Composer runs a docker compose subcommand in a materialized stack directory.
// The production adapter (execComposer) shells out via compose(); tests pass a
// fake that records the commands so Converge's sequencing is verifiable without
// Docker. Only execution is bound — composeConvergeCmds stays the pure, tested
// source of the command sequence.
type Composer interface {
	Compose(stackDir string, args ...string) error
}

// execComposer is the production Composer: it runs `docker compose` with the
// working directory and stdio that compose() configures.
type execComposer struct{}

func (execComposer) Compose(stackDir string, args ...string) error {
	return compose(stackDir, args...)
}

// composeError is a failed Compose command with the end of what it wrote on
// stderr. The text stays out of Error(): the terminal already showed it.
type composeError struct {
	error
	stderr string
}

func (e composeError) Unwrap() error { return e.error }

// defaultComposer is the Composer used by the exported bring-up/teardown
// entrypoints. Tests drive the unexported variants with a fake instead.
var defaultComposer Composer = execComposer{}
