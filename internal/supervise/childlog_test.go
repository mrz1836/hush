// Tests for childLogFile / childLogSet: the reopenable child log sinks.

package supervise

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readLogFile returns the content of path, failing the test on error.
func readLogFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // path is under t.TempDir
	require.NoError(t, err)
	return string(b)
}

// mustWrite writes s to w, failing the test on error.
func mustWrite(t *testing.T, w io.Writer, s string) {
	t.Helper()
	_, err := w.Write([]byte(s))
	require.NoError(t, err)
}

func TestChildLogReopenSignal_IsSIGUSR1(t *testing.T) {
	t.Parallel()
	assert.Equal(t, syscall.SIGUSR1, ChildLogReopenSignal)
}

// TestChildLogFile_ReopenFollowsRename is the newsyslog sequence: lines
// written before the reopen stay in the renamed file, lines written after
// it land in the new file at the original path.
func TestChildLogFile_ReopenFollowsRename(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "child.log")
	rotated := path + ".0"

	set := &childLogSet{}
	f, err := set.open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	mustWrite(t, f, "before\n")
	require.NoError(t, os.Rename(path, rotated))
	require.NoError(t, os.WriteFile(path, nil, 0o600)) // newsyslog creates the new, empty file
	mustWrite(t, f, "between\n")                       // still the renamed file: not reopened yet

	results := set.reopenAll()
	require.Len(t, results, 1)
	assert.Equal(t, path, results[0].path)
	require.NoError(t, results[0].err)

	mustWrite(t, f, "after\n")
	require.NoError(t, f.Close())

	assert.Equal(t, "before\nbetween\n", readLogFile(t, rotated))
	assert.Equal(t, "after\n", readLogFile(t, path))
}

// TestChildLogFile_ReopenCreatesMissingFile — when the rotator does not
// create the new file, reopen creates it with mode 0600.
func TestChildLogFile_ReopenCreatesMissingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "child.log")

	set := &childLogSet{}
	f, err := set.open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	require.NoError(t, os.Rename(path, path+".0"))
	require.NoError(t, f.reopen())
	mustWrite(t, f, "fresh\n")

	assert.Equal(t, "fresh\n", readLogFile(t, path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0o077, "group/other bits must not be set (mode=%v)", info.Mode().Perm())
}

// TestChildLogFile_ReopenAppendsToExistingFile — reopening a path that was
// not rotated keeps appending to the same content.
func TestChildLogFile_ReopenAppendsToExistingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "child.log")

	set := &childLogSet{}
	f, err := set.open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	mustWrite(t, f, "one\n")
	require.NoError(t, f.reopen())
	mustWrite(t, f, "two\n")

	assert.Equal(t, "one\ntwo\n", readLogFile(t, path))
}

// TestChildLogFile_ReopenFailureKeepsPreviousFile — when the path cannot be
// opened, reopen reports the error and output keeps going to the old file.
func TestChildLogFile_ReopenFailureKeepsPreviousFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "child.log")
	rotated := path + ".0"

	set := &childLogSet{}
	f, err := set.open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	mustWrite(t, f, "before\n")
	require.NoError(t, os.Rename(path, rotated))
	// A directory at the path makes the open fail, even for root.
	require.NoError(t, os.Mkdir(path, 0o700))

	results := set.reopenAll()
	require.Len(t, results, 1)
	require.Error(t, results[0].err)
	assert.Equal(t, path, results[0].path)

	mustWrite(t, f, "after\n")
	assert.Equal(t, "before\nafter\n", readLogFile(t, rotated))

	// Once the path is usable again, the next reopen succeeds.
	require.NoError(t, os.Remove(path))
	require.NoError(t, f.reopen())
	mustWrite(t, f, "recovered\n")
	assert.Equal(t, "recovered\n", readLogFile(t, path))
}

// TestChildLogFile_CloseRemovesFromSet — a closed file is no longer
// reopened, rejects writes, and a second Close is a no-op.
func TestChildLogFile_CloseRemovesFromSet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	set := &childLogSet{}

	a, err := set.open(filepath.Join(dir, "a.log"))
	require.NoError(t, err)
	b, err := set.open(filepath.Join(dir, "b.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })

	require.NoError(t, a.Close())
	require.NoError(t, a.Close(), "second Close must be a no-op")
	set.mu.Lock()
	_, stillTracked := set.files[a]
	set.mu.Unlock()
	assert.False(t, stillTracked, "a closed file must leave the set")

	_, err = a.Write([]byte("late\n"))
	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorIs(t, a.reopen(), errChildLogClosed)

	results := set.reopenAll()
	require.Len(t, results, 1)
	assert.Equal(t, filepath.Join(dir, "b.log"), results[0].path)
}

// TestChildLogSet_ReopenAllOrdersByPath — results are sorted by path, and
// two files on the same path (a reload swap) are both reopened.
func TestChildLogSet_ReopenAllOrdersByPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	set := &childLogSet{}
	paths := []string{
		filepath.Join(dir, "c.log"),
		filepath.Join(dir, "a.log"),
		filepath.Join(dir, "b.log"),
		filepath.Join(dir, "a.log"),
	}
	for _, p := range paths {
		f, err := set.open(p)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
	}

	results := set.reopenAll()
	got := make([]string, 0, len(results))
	for _, r := range results {
		require.NoError(t, r.err)
		got = append(got, filepath.Base(r.path))
	}
	assert.Equal(t, []string{"a.log", "a.log", "b.log", "c.log"}, got)
}

func TestChildLogSet_ReopenAllEmpty(t *testing.T) {
	t.Parallel()
	assert.Empty(t, (&childLogSet{}).reopenAll())
}

// TestChildLogSet_ReopenAllSkipsFileClosedMidway — a file that closes
// between reopenAll's snapshot and its reopen is left out of the result,
// and the descriptor reopen opened for it is not kept.
func TestChildLogSet_ReopenAllSkipsFileClosedMidway(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	set := &childLogSet{}
	live, err := set.open(filepath.Join(dir, "live.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = live.Close() })

	// Stand-in for the race: closed, but still in the snapshot.
	gone, err := openChildLogPath(filepath.Join(dir, "gone.log"))
	require.NoError(t, err)
	require.NoError(t, gone.Close())
	set.mu.Lock()
	set.files[&childLogFile{path: filepath.Join(dir, "gone.log"), f: gone, closed: true}] = struct{}{}
	set.mu.Unlock()

	results := set.reopenAll()
	require.Len(t, results, 1)
	assert.Equal(t, filepath.Join(dir, "live.log"), results[0].path)
	require.NoError(t, results[0].err)
}

// TestChildLogFile_ConcurrentWritesAcrossReopens — writers run while the
// file is rotated and reopened repeatedly. Every line ends up whole in
// exactly one file: nothing lost, nothing duplicated, nothing torn.
func TestChildLogFile_ConcurrentWritesAcrossReopens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "child.log")

	set := &childLogSet{}
	f, err := set.open(path)
	require.NoError(t, err)

	const writers, perWriter, rotations = 4, 500, 20

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				_, _ = fmt.Fprintf(f, "w%d-%04d\n", w, i)
			}
		}()
	}
	for r := range rotations {
		require.NoError(t, os.Rename(path, fmt.Sprintf("%s.%d", path, r)))
		for _, res := range set.reopenAll() {
			require.NoError(t, res.err)
		}
	}
	wg.Wait()
	require.NoError(t, f.Close())

	seen := countLines(t, path+"*", len("w0-0000"))
	assert.Len(t, seen, writers*perWriter, "every line must be present")
	for line, n := range seen {
		assert.Equalf(t, 1, n, "line %q written %d times", line, n)
	}
}

// countLines counts each line across the files matching glob, failing the
// test on any line whose length is not lineLen (a torn or merged write).
func countLines(t *testing.T, glob string, lineLen int) map[string]int {
	t.Helper()
	files, err := filepath.Glob(glob)
	require.NoError(t, err)
	seen := map[string]int{}
	for _, p := range files {
		sc := bufio.NewScanner(strings.NewReader(readLogFile(t, p)))
		for sc.Scan() {
			line := sc.Text()
			require.Lenf(t, line, lineLen, "torn line %q in %s", line, p)
			seen[line]++
		}
	}
	return seen
}
