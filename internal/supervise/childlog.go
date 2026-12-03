// Child log files: the stdout_path / stderr_path sinks and their reopen path.

package supervise

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"syscall"
)

// ChildLogReopenSignal is the signal that makes a running supervisor reopen
// the child's stdout_path / stderr_path files. Send it after an external
// tool (newsyslog, logrotate) renames a log file, so output moves to a fresh
// file at the configured path without restarting the child.
//
// SIGUSR1 rather than SIGHUP: `hush serve` already uses SIGHUP to reload
// the vault, and a Go program that does not handle SIGHUP exits on it. A
// supervisor built before this handler existed ignores SIGUSR1, so a
// rotation config that sends it is harmless on an older binary.
const ChildLogReopenSignal = syscall.SIGUSR1

// childLogFileMode is the permission used when a child log file is created.
const childLogFileMode = 0o600

// errChildLogClosed is returned by reopen once the file has been closed
// (its child has exited). Package-private: reopenAll skips such files.
var errChildLogClosed = errors.New("supervise: child log file closed")

// childLogFile is a child stdout/stderr sink backed by the file at path.
// reopen swaps the open file for a fresh open of the same path, so output
// follows the path after the file is renamed. Write, reopen and Close are
// safe for concurrent use; each Write lands whole in either the previous
// file or the new one.
type childLogFile struct {
	path string
	set  *childLogSet

	mu     sync.Mutex
	f      *os.File
	closed bool
}

// openChildLogPath opens path for appending, creating it with mode 0600.
func openChildLogPath(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, childLogFileMode) //nolint:gosec // path is operator-configured and validated upstream
}

// Write appends p to the current file. After Close it returns os.ErrClosed.
func (c *childLogFile) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, os.ErrClosed
	}
	return c.f.Write(p)
}

// Close closes the current file and removes it from its set. Later calls
// return nil.
func (c *childLogFile) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	f := c.f
	c.mu.Unlock()
	if c.set != nil {
		c.set.remove(c)
	}
	return f.Close()
}

// reopen opens the path again and makes the new file the write target. When
// the open fails the previous file stays in use, so output is never dropped.
// Returns errChildLogClosed when the file was closed before the swap.
func (c *childLogFile) reopen() error {
	nf, err := openChildLogPath(c.path)
	if err != nil {
		return fmt.Errorf("supervise: reopen child log: %w", err)
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = nf.Close()
		return errChildLogClosed
	}
	old := c.f
	c.f = nf
	c.mu.Unlock()
	// The new file is already the write target. close(2) releases the old
	// descriptor even when it reports an error, so there is nothing to undo.
	_ = old.Close()
	return nil
}

// childLogSet tracks the child log files that are open right now: those of
// the running child and, during a reload swap, of the candidate too. The
// zero value is ready to use.
type childLogSet struct {
	mu    sync.Mutex
	files map[*childLogFile]struct{}
}

// open opens path as a child log file and adds it to the set.
func (s *childLogSet) open(path string) (*childLogFile, error) {
	f, err := openChildLogPath(path)
	if err != nil {
		return nil, err
	}
	c := &childLogFile{path: path, set: s, f: f}
	s.mu.Lock()
	if s.files == nil {
		s.files = make(map[*childLogFile]struct{})
	}
	s.files[c] = struct{}{}
	s.mu.Unlock()
	return c, nil
}

// remove drops c from the set. Called by childLogFile.Close.
func (s *childLogSet) remove(c *childLogFile) {
	s.mu.Lock()
	delete(s.files, c)
	s.mu.Unlock()
}

// childLogReopen is the outcome of reopening one child log file.
type childLogReopen struct {
	path string
	err  error
}

// reopenAll reopens every open file in the set, ordered by path. Files
// closed while it runs are left out of the result.
func (s *childLogSet) reopenAll() []childLogReopen {
	s.mu.Lock()
	files := make([]*childLogFile, 0, len(s.files))
	for c := range s.files {
		files = append(files, c)
	}
	s.mu.Unlock()
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })

	out := make([]childLogReopen, 0, len(files))
	for _, c := range files {
		err := c.reopen()
		if errors.Is(err, errChildLogClosed) {
			continue
		}
		out = append(out, childLogReopen{path: c.path, err: err})
	}
	return out
}
