package docker

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDockerCLI puts a `docker` running script first on the PATH and returns the
// read end of what the command's terminal would show on stderr.
func fakeDockerCLI(t *testing.T, script string) *os.File {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = stderr; w.Close(); r.Close() })
	return r
}

func TestComposeStreamsStderrAndCarriesItInTheError(t *testing.T) {
	// Compose exits only once its first line has been seen on the terminal.
	dir := t.TempDir()
	r := fakeDockerCLI(t, `echo "Pool overlaps with other one on this address space" >&2
while [ ! -e seen ]; do sleep 0.01; done
exit 3`)
	done := make(chan error, 1)
	go func() { done <- execComposer{}.Compose(dir, "up") }()

	if err := r.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(r).ReadString('\n')
	if err := os.WriteFile(filepath.Join(dir, "seen"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := <-done
	if readErr != nil || !strings.HasPrefix(line, "Pool overlaps") {
		t.Errorf("while Compose ran the terminal showed %q (%v)", line, readErr)
	}
	if !subnetRefused(err) {
		t.Errorf("error does not carry Compose's stderr: %#v", err)
	}
	if err == nil || err.Error() != "exit status 3" {
		t.Errorf("error = %v, want only the exit status: the terminal showed the rest", err)
	}
}

// Compose's reason comes last, so the end is what is kept of a long output.
func TestComposeKeepsOnlyTheEndOfStderr(t *testing.T) {
	r := fakeDockerCLI(t, `i=0
while [ $i -lt 2000 ]; do echo "a line of progress that says nothing of use, $i" >&2; i=$((i+1)); done
echo "Pool overlaps with other one on this address space" >&2
exit 1`)
	go io.Copy(io.Discard, r)
	err := execComposer{}.Compose(t.TempDir(), "up")
	if !subnetRefused(err) {
		t.Fatalf("error does not carry the end of Compose's stderr: %v", err)
	}
	var ce composeError
	if errors.As(err, &ce); len(ce.stderr) > 16<<10 {
		t.Errorf("kept %d bytes of stderr, want a bounded tail", len(ce.stderr))
	}
}

// Compose draws its live progress only on a terminal, and the pipe that
// captures its stderr hides the one the developer is looking at.
func TestComposeProgressSurvivesTheCapture(t *testing.T) {
	for _, tc := range []struct {
		name           string
		terminal       bool
		progress, ansi string
		want           string
	}{
		{name: "terminal", terminal: true, want: "tty"},
		{name: "explicit auto", terminal: true, progress: "auto", want: "tty"},
		{name: "no terminal", want: ""},
		{name: "the developer's choice wins", terminal: true, progress: "plain", want: "plain"},
		// Compose refuses tty progress without ANSI.
		{name: "ANSI disabled", terminal: true, ansi: "never", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COMPOSE_PROGRESS", tc.progress)
			t.Setenv("COMPOSE_ANSI", tc.ansi)
			if got := composeProgress(tc.terminal); got != tc.want {
				t.Errorf("composeProgress(%v) = %q, want %q", tc.terminal, got, tc.want)
			}
		})
	}
}

func TestTheNullDeviceIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Error("isTerminal(/dev/null) = true")
	}
}
