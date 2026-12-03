// Tests for the child log reopen signal on a running Lifecycle.
//
// These tests send a real ChildLogReopenSignal to the test process, so they
// do not call t.Parallel: a sequential top-level test never overlaps another
// test, and no other test registers for the signal (the Go runtime ignores
// SIGUSR1 when nothing is registered).

package supervise

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mrz1836/hush/internal/supervise/config"
)

// countingChildLoop prints "out N" to stdout and "err N" to stderr every
// 20 ms until its parent (the test process) is gone. Each echo is a single
// short write, so lines are never torn.
const countingChildLoop = `i=0; while kill -0 $PPID 2>/dev/null; do i=$((i+1)); echo "out $i"; echo "err $i" >&2; sleep 0.02; done`

// lockedLog is a mutex-guarded log sink the test can read while the
// lifecycle writes to it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// completeLines returns the newline-terminated lines of path; a missing
// file has none. A trailing partial line is ignored.
func completeLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // path is under t.TempDir
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		b = b[:i+1]
	} else {
		return nil
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}

// newsyslogRotate does what newsyslog does to one file: rename it to
// <path>.0 and create a new, empty file at path. It does not signal anyone.
func newsyslogRotate(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Rename(path, path+".0"))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// sendReopenSignal sends ChildLogReopenSignal to the test process, the way
// newsyslog signals the pid in the supervisor's pid_file.
func sendReopenSignal(t *testing.T) {
	t.Helper()
	require.NoError(t, syscall.Kill(os.Getpid(), ChildLogReopenSignal))
}

// startReopenLifecycle starts a Lifecycle whose child output goes to
// stdout_path / stderr_path files (when outPath / errPath are non-empty)
// and which handles ChildLogReopenSignal. It returns the lifecycle, its
// log, and a stop function that cancels Run and waits for it to return.
func startReopenLifecycle(t *testing.T, cmd []string, outPath, errPath string) (*testLifecycle, *lockedLog, func()) {
	t.Helper()
	tl := newTestLifecycle(t, cmd, func(c *config.Supervisor) {
		c.Child.StdoutPath = outPath
		c.Child.StderrPath = errPath
	})
	logs := &lockedLog{}
	tl.lc.deps.Logger = slog.New(slog.NewTextHandler(logs, nil))
	tl.lc.deps.ReopenSignal = ChildLogReopenSignal
	tl.vault.QueueOK()

	cancel, done := runWithCancel(tl)
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err, "Run")
		case <-time.After(20 * time.Second):
			t.Fatalf("Run did not exit after cancel")
		}
	}
	t.Cleanup(stop)

	eventually(t, "reach StateRunning", 5*time.Second, func() bool {
		return snapshotState(tl) == StateRunning
	})
	return tl, logs, stop
}

// assertContiguous checks that lines are "<prefix> 1" … "<prefix> N" in
// order: no line lost, none duplicated.
func assertContiguous(t *testing.T, prefix string, lines []string) {
	t.Helper()
	require.NotEmpty(t, lines)
	for i, line := range lines {
		require.Equalf(t, fmt.Sprintf("%s %d", prefix, i+1), line, "line %d", i+1)
	}
}

// TestLifecycle_ReopenSignalMovesChildLogsToNewFiles — after a
// newsyslog-style rotation and the reopen signal, the child's stdout and
// stderr land in the new files at the configured paths, the rotated files
// stop growing, the child is not restarted, and no line is lost or
// duplicated across the swap.
func TestLifecycle_ReopenSignalMovesChildLogsToNewFiles(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "child.log")
	errPath := filepath.Join(dir, "child.err.log")
	tl, logs, stop := startReopenLifecycle(t, []string{"/bin/sh", "-c", countingChildLoop}, outPath, errPath)

	eventually(t, "child writes to both files", 5*time.Second, func() bool {
		return len(completeLines(t, outPath)) >= 3 && len(completeLines(t, errPath)) >= 3
	})
	pid := currentChildPID(t, tl)
	require.Positive(t, pid)

	newsyslogRotate(t, outPath)
	newsyslogRotate(t, errPath)

	// Without the signal, output keeps going to the renamed files: the bug.
	before := len(completeLines(t, outPath+".0"))
	eventually(t, "rotated stdout file still grows before the signal", 5*time.Second, func() bool {
		return len(completeLines(t, outPath+".0")) > before
	})
	assert.Empty(t, completeLines(t, outPath), "nothing reaches the new file before the signal")

	sendReopenSignal(t)

	eventually(t, "new files receive lines after the signal", 5*time.Second, func() bool {
		return len(completeLines(t, outPath)) >= 3 && len(completeLines(t, errPath)) >= 3
	})
	rotatedOut := len(completeLines(t, outPath+".0"))
	rotatedErr := len(completeLines(t, errPath+".0"))
	newOut := len(completeLines(t, outPath))
	eventually(t, "new stdout file keeps growing", 5*time.Second, func() bool {
		return len(completeLines(t, outPath)) >= newOut+5
	})
	assert.Len(t, completeLines(t, outPath+".0"), rotatedOut, "rotated stdout file must stop growing")
	assert.Len(t, completeLines(t, errPath+".0"), rotatedErr, "rotated stderr file must stop growing")

	assert.Equal(t, pid, currentChildPID(t, tl), "child must not be restarted")
	assert.Zero(t, tl.lc.inputs.RestartCount(), "no restart")
	assert.Equal(t, StateRunning, snapshotState(tl))

	stop()

	for _, s := range []struct{ prefix, path string }{{"out", outPath}, {"err", errPath}} {
		rotated := completeLines(t, s.path+".0")
		fresh := completeLines(t, s.path)
		require.NotEmpty(t, rotated)
		require.NotEmpty(t, fresh)
		assertContiguous(t, s.prefix, append(rotated, fresh...))
	}

	out := logs.String()
	assert.Contains(t, out, "supervise: child log reopened")
	assert.Contains(t, out, outPath)
	assert.Contains(t, out, errPath)
	assert.NotContains(t, out, "reopen failed")
}

// TestLifecycle_ReopenSignalFailureKeepsWritingToOldFile — when the path
// cannot be opened, the failure is logged and the child's output keeps
// going to the old file. A later signal, once the path is usable,
// reopens it.
func TestLifecycle_ReopenSignalFailureKeepsWritingToOldFile(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "child.log")
	tl, logs, stop := startReopenLifecycle(t, []string{"/bin/sh", "-c", countingChildLoop}, outPath, "")

	eventually(t, "child writes stdout", 5*time.Second, func() bool {
		return len(completeLines(t, outPath)) >= 3
	})
	pid := currentChildPID(t, tl)

	require.NoError(t, os.Rename(outPath, outPath+".0"))
	require.NoError(t, os.Mkdir(outPath, 0o700)) // the path cannot be opened as a file
	sendReopenSignal(t)

	eventually(t, "reopen failure is logged", 5*time.Second, func() bool {
		return strings.Contains(logs.String(), "supervise: child log reopen failed; still writing to the previous file")
	})
	n := len(completeLines(t, outPath+".0"))
	eventually(t, "output keeps going to the old file", 5*time.Second, func() bool {
		return len(completeLines(t, outPath+".0")) >= n+3
	})
	assert.Equal(t, pid, currentChildPID(t, tl), "child must not be restarted")

	require.NoError(t, os.Remove(outPath))
	sendReopenSignal(t)
	eventually(t, "a later signal reopens the path", 5*time.Second, func() bool {
		return len(completeLines(t, outPath)) >= 3
	})

	stop()
	assertContiguous(t, "out", append(completeLines(t, outPath+".0"), completeLines(t, outPath)...))
	assert.Contains(t, logs.String(), "supervise: child log reopened")
}

// TestLifecycle_ReopenSignalWithoutLogPaths — with no stdout_path or
// stderr_path the signal is still handled: it is logged and the child keeps
// running.
func TestLifecycle_ReopenSignalWithoutLogPaths(t *testing.T) {
	tl, logs, _ := startReopenLifecycle(t, longChildCmd(), "", "")
	pid := currentChildPID(t, tl)
	require.Positive(t, pid)

	sendReopenSignal(t)

	eventually(t, "signal is logged", 5*time.Second, func() bool {
		return strings.Contains(logs.String(), "supervise: child log reopen requested; no child log files are open")
	})
	assert.Equal(t, pid, currentChildPID(t, tl), "child must not be restarted or signalled")
	assert.Equal(t, StateRunning, snapshotState(tl))
}

// TestLifecycle_ChildLogsLeaveSetWhenChildExits — a child's log files are
// removed from the reopen set when it exits, and its replacement's files
// are added, so the set never holds stale descriptors.
func TestLifecycle_ChildLogsLeaveSetWhenChildExits(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "child.log")
	errPath := filepath.Join(dir, "child.err.log")
	tl, _, stop := startReopenLifecycle(t, longChildCmd(), outPath, errPath)

	countOpen := func() int {
		tl.lc.childLogs.mu.Lock()
		defer tl.lc.childLogs.mu.Unlock()
		return len(tl.lc.childLogs.files)
	}
	require.Equal(t, 2, countOpen())

	first := currentChildPID(t, tl)
	tl.vault.QueueOK()
	require.NoError(t, syscall.Kill(first, syscall.SIGKILL))
	eventually(t, "child is restarted", 10*time.Second, func() bool {
		pid := currentChildPID(t, tl)
		return pid > 0 && pid != first && snapshotState(tl) == StateRunning
	})
	eventually(t, "only the new child's files are open", 5*time.Second, func() bool {
		return countOpen() == 2
	})

	stop()
	assert.Zero(t, countOpen(), "all child log files are closed after shutdown")
}
