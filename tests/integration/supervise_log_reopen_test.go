//go:build integration

// Child log reopen through the real CLI: a `hush supervise` process (the
// compiled binary, not an in-process Lifecycle) writes its child's stdout
// and stderr to stdout_path / stderr_path. The test rotates both files the
// way newsyslog does (rename, create an empty file, no signal), then sends
// SIGUSR1 to the pid in the supervisor's pid_file.
//
// Contracts:
//
//	A — pid_file holds the supervisor's pid, not the child's.
//	B — Before the signal, output still goes to the renamed files.
//	C — After the signal, output goes to the new files at the configured
//	    paths and the renamed files stop growing.
//	D — The child is neither restarted nor signalled: every line carries
//	    the same child pid, and no line is lost or duplicated.
//	E — The supervisor logs the reopen of each path.
package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/mrz1836/hush/internal/testutil"
	"github.com/mrz1836/hush/tests/integration/harness"
)

// reopenChildLoop prints "out <pid> <n>" to stdout and "err <pid> <n>" to
// stderr every 20 ms until its parent (the supervisor) is gone.
const reopenChildLoop = `i=0; while kill -0 $PPID 2>/dev/null; do i=$((i+1)); echo "out $$ $i"; echo "err $$ $i" >&2; sleep 0.02; done`

// reopenLockedBuffer collects the supervisor's own stdout/stderr.
type reopenLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *reopenLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *reopenLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// reopenLines returns the complete (newline-terminated) lines of path.
func reopenLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	i := bytes.LastIndexByte(b, '\n')
	if i < 0 {
		return nil
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b[:i+1]))
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// reopenWait polls fn every 10 ms until it is true or timeout elapses.
func reopenWait(t *testing.T, what string, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSuperviseBinary_ReopensChildLogsOnSIGUSR1(t *testing.T) {
	sup := startReopenSupervisor(t)
	reopenWait(t, "child writes to both files", 30*time.Second, func() bool {
		return len(reopenLines(t, sup.outPath)) >= 3 && len(reopenLines(t, sup.errPath)) >= 3
	})

	// Contract A — the pid_file names the supervisor process.
	pid := sup.pidFromFile(t)
	if pid != sup.cmd.Process.Pid {
		t.Fatalf("pid_file holds %d, want the supervisor pid %d", pid, sup.cmd.Process.Pid)
	}

	reopenRotate(t, sup.outPath)
	reopenRotate(t, sup.errPath)

	// Contract B — without the signal, output keeps going to the renamed file.
	n := len(reopenLines(t, sup.outPath+".0"))
	reopenWait(t, "renamed stdout file grows before the signal", 10*time.Second, func() bool {
		return len(reopenLines(t, sup.outPath+".0")) > n
	})
	if got := reopenLines(t, sup.outPath); len(got) != 0 {
		t.Fatalf("new stdout file received %d lines before the signal", len(got))
	}

	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("send SIGUSR1 to %d: %v", pid, err)
	}

	// Contract C — output moves to the new files; the renamed files stop.
	reopenWait(t, "new files receive lines after the signal", 10*time.Second, func() bool {
		return len(reopenLines(t, sup.outPath)) >= 3 && len(reopenLines(t, sup.errPath)) >= 3
	})
	rotatedOut, rotatedErr := len(reopenLines(t, sup.outPath+".0")), len(reopenLines(t, sup.errPath+".0"))
	fresh := len(reopenLines(t, sup.outPath))
	reopenWait(t, "new stdout file keeps growing", 10*time.Second, func() bool {
		return len(reopenLines(t, sup.outPath)) >= fresh+5
	})
	if got := len(reopenLines(t, sup.outPath+".0")); got != rotatedOut {
		t.Errorf("renamed stdout file grew after the signal: %d → %d lines", rotatedOut, got)
	}
	if got := len(reopenLines(t, sup.errPath+".0")); got != rotatedErr {
		t.Errorf("renamed stderr file grew after the signal: %d → %d lines", rotatedErr, got)
	}

	// Contract D — one child pid throughout; no line lost or duplicated.
	assertOneChildNoGaps(t, "out", sup.outPath)
	assertOneChildNoGaps(t, "err", sup.errPath)

	// Contract E — the supervisor logged both reopens and is still running.
	sup.assertReopenLogged(t, sup.outPath)
	sup.assertReopenLogged(t, sup.errPath)
	sup.assertRunning(t)
}

// reopenSupervisor is a running `hush supervise` process under test.
type reopenSupervisor struct {
	cmd     *exec.Cmd
	log     *reopenLockedBuffer
	exited  chan error
	outPath string
	errPath string
	pidPath string
}

// startReopenSupervisor starts the harness vault server and a real
// `hush supervise` process whose child is reopenChildLoop, with
// stdout_path / stderr_path in a fresh directory. The process is stopped
// with SIGTERM when the test ends.
func startReopenSupervisor(t *testing.T) *reopenSupervisor {
	t.Helper()
	bin := harness.BuildHushBinary(t)

	vault := harness.NewVault(t, map[string]string{"EXAMPLE_TOKEN": testutil.SentinelSecret(99)})
	clientKey, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	vault.RegisterClient(t, 7, clientKey.PubKey().ToECDSA())
	discord := harness.NewDiscord(t)
	discord.Stub().ApproveAll = true
	srv := harness.NewServer(t, harness.ServerOpts{Vault: vault, Logger: harness.NewLogCapture(t), Discord: discord})

	dir := testutil.ShortTempDir(t, "hreopen-")
	keyFile := filepath.Join(dir, "client.key")
	if err = os.WriteFile(keyFile, []byte(hex.EncodeToString(clientKey.Serialize())), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	sup := &reopenSupervisor{
		log:     &reopenLockedBuffer{},
		exited:  make(chan error, 1),
		outPath: filepath.Join(dir, "child.log"),
		errPath: filepath.Join(dir, "child.err.log"),
		pidPath: filepath.Join(dir, "supervise.pid"),
	}
	tomlPath := filepath.Join(dir, "reopen.toml")
	toml := fmt.Sprintf(`name = "reopen-test"
reason = "child log reopen test"
server_url = %q
client_machine_index = 7
client_key_file = %q
session_type = "supervisor"
requested_ttl = "1h"
refresh_window = "09:00-10:00"
boot_retry_timeout = "30s"
status_socket = %q
pid_file = %q
audit_log = %q
cache_secrets_for_restart = false

scope = ["EXAMPLE_TOKEN"]

[child]
command = ["/bin/sh", "-c", %q]
working_dir = "/tmp"
env_passthrough = ["PATH"]
stdout_path = %q
stderr_path = %q
`, srv.URL(), keyFile, filepath.Join(dir, "s.sock"), sup.pidPath, filepath.Join(dir, "audit.jsonl"),
		reopenChildLoop, sup.outPath, sup.errPath)
	if err = os.WriteFile(tomlPath, []byte(toml), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}

	// WithoutCancel: the cleanup below stops the process with SIGTERM; the
	// test context's cancellation must not SIGKILL it first.
	sup.cmd = exec.CommandContext(context.WithoutCancel(t.Context()), bin, "supervise", tomlPath) //nolint:gosec // test-built binary and test-owned config
	sup.cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir}
	sup.cmd.Stdout = sup.log
	sup.cmd.Stderr = sup.log
	if err = sup.cmd.Start(); err != nil {
		t.Fatalf("start hush supervise: %v", err)
	}
	go func() { sup.exited <- sup.cmd.Wait() }()
	t.Cleanup(func() { sup.stop(t) })
	return sup
}

// stop sends SIGTERM and waits for the process, killing it after 20 s. On
// a failed test it prints the supervisor's own output.
func (s *reopenSupervisor) stop(t *testing.T) {
	t.Helper()
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.exited:
	case <-time.After(20 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
	if t.Failed() {
		t.Logf("supervisor output:\n%s", s.log.String())
	}
}

// pidFromFile returns the pid recorded in the supervisor's pid_file.
func (s *reopenSupervisor) pidFromFile(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(s.pidPath)
	if err != nil {
		t.Fatalf("read pid_file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid_file content %q: %v", raw, err)
	}
	return pid
}

// assertReopenLogged checks that one supervisor log line records the
// reopen of path.
func (s *reopenSupervisor) assertReopenLogged(t *testing.T, path string) {
	t.Helper()
	for _, line := range strings.Split(s.log.String(), "\n") {
		if strings.Contains(line, "supervise: child log reopened") && strings.Contains(line, path) {
			return
		}
	}
	t.Errorf("supervisor log has no reopen line for %s", path)
}

// assertRunning fails the test when the supervisor process has exited.
func (s *reopenSupervisor) assertRunning(t *testing.T) {
	t.Helper()
	select {
	case err := <-s.exited:
		s.exited <- err // keep it for stop
		t.Fatalf("supervisor exited: %v", err)
	default:
	}
}

// reopenRotate rotates path the way newsyslog does: rename it to
// <path>.0 and create an empty file at path. It sends no signal.
func reopenRotate(t *testing.T, path string) {
	t.Helper()
	if err := os.Rename(path, path+".0"); err != nil {
		t.Fatalf("rename %s: %v", path, err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
}

// assertOneChildNoGaps checks that <path>.0 followed by <path> holds
// "<prefix> <pid> 1" … "<prefix> <pid> N": one child pid, no line lost or
// duplicated across the reopen.
func assertOneChildNoGaps(t *testing.T, prefix, path string) {
	t.Helper()
	lines := append(reopenLines(t, path+".0"), reopenLines(t, path)...)
	if len(lines) == 0 {
		t.Fatalf("no %s lines", prefix)
	}
	childPID := strings.Fields(lines[0])[1]
	for i, line := range lines {
		if want := fmt.Sprintf("%s %s %d", prefix, childPID, i+1); line != want {
			t.Fatalf("%s line %d = %q, want %q (lost, duplicated or restarted)", prefix, i+1, line, want)
		}
	}
}
