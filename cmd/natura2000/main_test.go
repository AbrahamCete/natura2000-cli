package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/cli"
)

func TestExplicitBlankBaseURLFailsClosedWithoutNetwork(t *testing.T) {
	for _, val := range []string{"", "   "} {
		var out, errBuf bytes.Buffer
		lookup := func(key string) (string, bool) {
			if key == "NATURA2000_BASE_URL" {
				return val, true
			}
			return "", false
		}
		code := runMain(context.Background(), []string{"layers"}, lookup, strings.NewReader(""), &out, &errBuf)
		if code != cli.ExitUsage {
			t.Fatalf("explicit blank NATURA2000_BASE_URL=%q: got exit %d, want %d (stderr=%q)", val, code, cli.ExitUsage, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "NATURA2000_BASE_URL must not be empty") {
			t.Fatalf("unexpected stderr for %q: %q", val, errBuf.String())
		}
	}
}

func TestClosedStdoutPipeExits1InsteadOfSIGPIPE(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGPIPE closed-pipe test is Unix-specific")
	}
	bin := filepath.Join(t.TempDir(), "natura2000-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	_ = r.Close()
	defer w.Close()

	var stderr bytes.Buffer
	cmd := exec.Command(bin, "version")
	cmd.Stdout = w
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		t.Fatal("expected non-zero exit on closed stdout pipe")
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected *exec.ExitError, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != cli.ExitUpstream {
		t.Fatalf("expected exit code %d on closed stdout pipe, got %d (stderr=%q)", cli.ExitUpstream, exitErr.ExitCode(), stderr.String())
	}
	if !strings.Contains(stderr.String(), `"error"`) {
		t.Fatalf("expected structured JSON error on stderr, got %q", stderr.String())
	}
}

func TestMCPSIGTERMShutsDownCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM test is Unix-specific")
	}
	bin := filepath.Join(t.TempDir(), "natura2000-mcp-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stdin: %v", err)
	}
	defer inW.Close()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe stdout: %v", err)
	}
	defer outR.Close()

	var stderr bytes.Buffer
	cmd := exec.Command(bin, "mcp")
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mcp: %v", err)
	}
	_ = inR.Close()
	_ = outW.Close()

	pingLineCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(outR)
		if sc.Scan() {
			pingLineCh <- sc.Text()
		}
		close(pingLineCh)
	}()

	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
	select {
	case line, ok := <-pingLineCh:
		if !ok || !strings.Contains(line, `"id":1`) {
			t.Fatalf("expected ping response before SIGTERM, got ok=%v line=%q (stderr=%q)", ok, line, stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("timed out waiting for MCP ping readiness (stderr=%q)", stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("expected clean exit 0 on SIGTERM, got %v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("mcp did not exit promptly after SIGTERM")
	}
}

func TestBlockedCLIStdoutTerminatesOnSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM blocked-pipe test is Unix-specific")
	}
	bin := filepath.Join(t.TempDir(), "natura2000-sigterm-test")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	bigDesc := strings.Repeat("A", 220*1024)
	fetched := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"type":"FeatureCollection","numberMatched":1,"numberReturned":1,"features":[{"type":"Feature","id":"f1","geometry":null,"properties":{"id_ref":"ES0000024","nombre":"Doñana","descripcion":%q}}]}`, bigDesc)
		select {
		case fetched <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer outR.Close()

	var stderr bytes.Buffer
	cmd := exec.Command(bin, "site", "ES0000024", "--dataset", "rn2000")
	cmd.Env = append(os.Environ(), "NATURA2000_BASE_URL="+srv.URL)
	cmd.Stdout = outW
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cli: %v", err)
	}
	_ = outW.Close()

	select {
	case <-fetched:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("CLI never fetched mock response")
	}
	time.Sleep(100 * time.Millisecond)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		if err == nil {
			t.Fatal("expected non-zero exit when blocked stdout write is terminated by SIGTERM")
		}
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Process.Kill()
		t.Fatalf("CLI did not exit promptly after SIGTERM on blocked stdout pipe (stderr=%q)", stderr.String())
	}
}
