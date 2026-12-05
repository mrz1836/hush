package scan

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plainNeedle is a test Needle backed by an ordinary byte slice.
type plainNeedle struct {
	v   []byte
	err error
}

func (p plainNeedle) Len() int { return len(p.v) }

func (p plainNeedle) Use(fn func(b []byte)) error {
	if p.err != nil {
		return p.err
	}
	fn(p.v)
	return nil
}

func needles(values ...string) []Needle {
	out := make([]Needle, 0, len(values))
	for _, v := range values {
		out = append(out, plainNeedle{v: []byte(v)})
	}
	return out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

const (
	valueA = "needle-value-alpha-0123456789"
	valueB = "needle-value-bravo-9876543210"
)

func TestRun_FindsLiteralCopies(t *testing.T) {
	root := t.TempDir()
	hit := filepath.Join(root, "a", "config.json")
	deep := filepath.Join(root, "b", "c", "d", "log.txt")
	miss := filepath.Join(root, "b", "clean.txt")
	writeFile(t, hit, `{"token":"`+valueA+`"}`)
	writeFile(t, deep, "line one\nsecond "+valueB+" line\n")
	writeFile(t, miss, "nothing to see here")

	res, err := Run(t.Context(), []string{root}, needles(valueA, valueB), Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{hit, deep}, res.Matches)
	assert.Equal(t, 3, res.Scanned)
	assert.True(t, res.Complete())
}

func TestRun_ResultHoldsPathsOnly(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "f.txt"), "prefix "+valueA+" suffix")

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{})
	require.NoError(t, err)
	for _, list := range [][]string{res.Matches, res.Unreadable, res.Oversize} {
		for _, p := range list {
			assert.NotContains(t, p, valueA)
		}
	}
}

func TestRun_ValueSpanningChunkBoundary(t *testing.T) {
	const chunk = 16
	for offset := range 40 {
		content := strings.Repeat("x", offset) + valueA + strings.Repeat("y", 7)
		root := t.TempDir()
		path := filepath.Join(root, "f")
		writeFile(t, path, content)

		res, err := Run(t.Context(), []string{root}, needles(valueA), Options{ChunkSize: chunk})
		require.NoError(t, err, "offset %d", offset)
		assert.Equal(t, []string{path}, res.Matches, "offset %d", offset)
	}
}

func TestRun_PartialValueIsNotAMatch(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "f"), valueA[:len(valueA)-1])

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{ChunkSize: 8})
	require.NoError(t, err)
	assert.Empty(t, res.Matches)
	assert.Equal(t, 1, res.Scanned)
}

func TestRun_SingleFileRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "only.txt")
	writeFile(t, path, valueB)

	res, err := Run(t.Context(), []string{path}, needles(valueB), Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{path}, res.Matches)
}

func TestRun_MissingRootIsUnreadable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	res, err := Run(t.Context(), []string{missing}, needles(valueA), Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{missing}, res.Unreadable)
	assert.False(t, res.Complete())
}

func TestRun_OversizeFilesAreListedNotRead(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "big.bin")
	small := filepath.Join(root, "small.txt")
	writeFile(t, big, strings.Repeat("z", 100)+valueA)
	writeFile(t, small, valueA)

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{MaxFileSize: 64})
	require.NoError(t, err)
	assert.Equal(t, []string{big}, res.Oversize)
	assert.Equal(t, []string{small}, res.Matches)
	assert.False(t, res.Complete())
}

func TestRun_DoesNotFollowSymlinks(t *testing.T) {
	outside := t.TempDir()
	target := filepath.Join(outside, "real.txt")
	writeFile(t, target, valueA)
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "dir"), 0o700))
	writeFile(t, filepath.Join(outside, "dir", "inner.txt"), valueA)

	root := t.TempDir()
	require.NoError(t, os.Symlink(target, filepath.Join(root, "file-link")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "dir"), filepath.Join(root, "dir-link")))

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{})
	require.NoError(t, err)
	assert.Empty(t, res.Matches)
	assert.Zero(t, res.Scanned)
}

func TestRun_SkipDirs(t *testing.T) {
	root := t.TempDir()
	skipped := filepath.Join(root, "skip")
	kept := filepath.Join(root, "keep", "f.txt")
	writeFile(t, filepath.Join(skipped, "f.txt"), valueA)
	writeFile(t, kept, valueA)

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{SkipDirs: []string{skipped + "/"}})
	require.NoError(t, err)
	assert.Equal(t, []string{kept}, res.Matches)
}

func TestRun_OnMatchCalledPerMatch(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "a.txt")
	b := filepath.Join(root, "b.txt")
	writeFile(t, a, valueA)
	writeFile(t, b, valueB)
	writeFile(t, filepath.Join(root, "c.txt"), "clean")

	var seen []string
	_, err := Run(t.Context(), []string{root}, needles(valueA, valueB), Options{
		OnMatch: func(p string) { seen = append(seen, p) },
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{a, b}, seen)
}

func TestRun_InputValidation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	_, err := Run(ctx, nil, needles(valueA), Options{})
	require.ErrorIs(t, err, ErrNoRoots)

	_, err = Run(ctx, []string{root}, nil, Options{})
	require.ErrorIs(t, err, ErrNoNeedles)

	_, err = Run(ctx, []string{root}, needles(valueA, ""), Options{})
	require.ErrorIs(t, err, ErrEmptyNeedle)
}

func TestRun_CancelledContextStops(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "f.txt"), valueA)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res, err := Run(ctx, []string{root}, needles(valueA), Options{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, res.Matches)
}

var errDestroyed = errors.New("destroyed")

func TestRun_UnavailableNeedleStopsTheScan(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "f.txt"), valueA)
	bad := []Needle{plainNeedle{v: []byte(valueA), err: errDestroyed}}

	_, err := Run(t.Context(), []string{root}, bad, Options{})
	require.ErrorIs(t, err, ErrNeedleUnavailable)
	require.ErrorIs(t, err, errDestroyed)
}

func TestResult_Complete(t *testing.T) {
	assert.True(t, Result{Matches: []string{"m"}}.Complete())
	assert.False(t, Result{Unreadable: []string{"u"}}.Complete())
	assert.False(t, Result{Oversize: []string{"o"}}.Complete())
}

func TestDefaultSkipDirs(t *testing.T) {
	assert.Equal(t, []string{"/proc", "/sys", "/dev"}, DefaultSkipDirs())
}

// failingReader returns some bytes, then a non-EOF error.
type failingReader struct{ sent bool }

var errIO = errors.New("io failure")

func (f *failingReader) Read(p []byte) (int, error) {
	if f.sent {
		return 0, errIO
	}
	f.sent = true
	return copy(p, "harmless bytes"), nil
}

func (f *failingReader) Close() error { return nil }

func TestScanner_ReadAndOpenErrorsAreUnreadable(t *testing.T) {
	root := t.TempDir()
	readFail := filepath.Join(root, "read-fail.txt")
	openFail := filepath.Join(root, "open-fail.txt")
	writeFile(t, readFail, strings.Repeat("a", 64))
	writeFile(t, openFail, valueA)

	s := newScanner(needles(valueA), len(valueA), Options{ChunkSize: 4})
	s.open = func(path string) (io.ReadCloser, error) {
		if path == openFail {
			return nil, os.ErrPermission
		}
		return &failingReader{}, nil
	}
	require.NoError(t, filepath.WalkDir(root, s.visitor(t.Context())))
	res := s.result()
	assert.Equal(t, []string{openFail, readFail}, res.Unreadable)
	assert.Empty(t, res.Matches)
	assert.Zero(t, res.Scanned)
}

func TestScanner_BufferClearedAfterFile(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "f.txt"), "before "+valueA+" after")

	s := newScanner(needles(valueA), len(valueA), Options{ChunkSize: 8})
	require.NoError(t, filepath.WalkDir(root, s.visitor(t.Context())))
	assert.Equal(t, make([]byte, len(s.buf)), s.buf)
}
