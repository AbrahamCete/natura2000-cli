//go:build unix

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/cli"
)

// M07: Invalid startup NATURA2000_BASE_URL must honor signal cancellation when stderr is blocked.
func TestM07InvalidStartupConfigBlockedStderrExitsOnFirstSIGTERM(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "natura2000-m07-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	cases := []struct {
		name string
		env  string
		args []string
	}{
		{name: "blank env json mode", env: "", args: []string{"layers"}},
		{name: "whitespace env human mode", env: "   ", args: []string{"version", "--human"}},
		{name: "whitespace env mcp mode", env: "   ", args: []string{"mcp"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errR, errW, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			defer errR.Close()

			// Prefill the stderr pipe buffer so the child's next write blocks.
			_ = errW.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
			chunk := bytes.Repeat([]byte("X"), 4096)
			for {
				_, werr := errW.Write(chunk)
				if werr != nil {
					break
				}
			}
			_ = errW.SetWriteDeadline(time.Time{})

			cmd := exec.Command(bin, tc.args...)
			cmd.Env = append(os.Environ(), "NATURA2000_BASE_URL="+tc.env)
			cmd.Stderr = errW
			if err := cmd.Start(); err != nil {
				_ = errW.Close()
				t.Fatalf("start cli: %v", err)
			}
			_ = errW.Close()

			time.Sleep(120 * time.Millisecond)
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				_ = cmd.Process.Kill()
				t.Fatalf("send SIGTERM: %v", err)
			}

			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()
			select {
			case err := <-waitCh:
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("expected exit 2, got %v", err)
				}
				if exitErr.ExitCode() != cli.ExitUsage {
					t.Fatalf("expected exit %d on first SIGTERM, got %d", cli.ExitUsage, exitErr.ExitCode())
				}
			case <-time.After(1500 * time.Millisecond):
				_ = cmd.Process.Signal(syscall.SIGTERM)
				_ = cmd.Process.Kill()
				t.Fatal("process remained blocked on stderr after first SIGTERM")
			}
		})
	}
}
