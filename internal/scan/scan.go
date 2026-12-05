// Package scan finds regular files that contain a literal copy of any of
// a set of secret values, without exposing the values.
//
// The values never leave the caller's secure storage: each [Needle]
// lends its bytes to a callback for the duration of one comparison.
// File contents are read in fixed-size chunks that overlap by
// (longest needle − 1) bytes, so a value that spans a chunk boundary is
// still found, and the read buffer is cleared after every file. A
// [Result] carries file paths only — never values, offsets or the
// surrounding bytes.
//
// The walk does not follow symbolic links, reads only regular files
// (never devices, FIFOs or sockets), and reports every path it could not
// read or chose not to read, so an empty Matches list is never a silent
// false "clean".
package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// Needle is one secret value to look for. *securebytes.SecureBytes
// satisfies it.
type Needle interface {
	// Len reports the value's length in bytes.
	Len() int
	// Use lends the value to fn for the duration of the call.
	Use(fn func(b []byte)) error
}

const (
	// DefaultMaxFileSize bounds the size of a file the scanner will
	// read. Larger regular files are listed in [Result.Oversize] and not
	// read.
	DefaultMaxFileSize int64 = 256 << 20
	// defaultChunkSize is the read granularity, before overlap.
	defaultChunkSize = 1 << 20
)

// Sentinel errors returned by [Run].
var (
	// ErrNoRoots is returned when no root path is given.
	ErrNoRoots = errors.New("scan: no roots")
	// ErrNoNeedles is returned when no value is given.
	ErrNoNeedles = errors.New("scan: no needles")
	// ErrEmptyNeedle is returned when a value is empty; an empty value
	// would match every file.
	ErrEmptyNeedle = errors.New("scan: empty needle")
	// ErrNeedleUnavailable is returned when a value can no longer be
	// read (for example, it was destroyed mid-scan). The scan stops
	// rather than report a partial result as complete.
	ErrNeedleUnavailable = errors.New("scan: needle unavailable")
)

// Options tunes a scan. The zero value uses the defaults.
type Options struct {
	// MaxFileSize caps the size of a file that is read; ≤0 selects
	// [DefaultMaxFileSize].
	MaxFileSize int64
	// SkipDirs lists directories that are not descended into. Entries
	// are compared after [filepath.Clean].
	SkipDirs []string
	// OnMatch, when set, is called with each matching path as soon as
	// it is found (in walk order).
	OnMatch func(path string)
	// ChunkSize sets the read granularity; ≤0 selects the default.
	// Exposed for tests that exercise chunk boundaries.
	ChunkSize int
}

// Result lists what a scan found. Every slice holds paths only and is
// sorted.
type Result struct {
	// Matches lists files that contain at least one value.
	Matches []string
	// Unreadable lists paths that could not be read (missing roots,
	// permission errors, I/O errors).
	Unreadable []string
	// Oversize lists regular files larger than the size cap; they were
	// not read.
	Oversize []string
	// Scanned counts the regular files that were read.
	Scanned int
}

// Complete reports whether every candidate file was read.
func (r Result) Complete() bool {
	return len(r.Unreadable) == 0 && len(r.Oversize) == 0
}

// DefaultSkipDirs returns the pseudo-filesystem mount points a scan
// should never descend into (their "files" are kernel state, not data at
// rest, and some are unbounded).
func DefaultSkipDirs() []string {
	return []string{"/proc", "/sys", "/dev"}
}

// Run walks each root and reports every regular file that contains a
// literal copy of any needle. A per-path problem (unreadable directory,
// permission denied, oversize file) is recorded in the Result and the
// walk continues; Run returns an error only for invalid input, a
// cancelled ctx, or an unavailable needle.
func Run(ctx context.Context, roots []string, needles []Needle, opts Options) (Result, error) {
	if len(roots) == 0 {
		return Result{}, ErrNoRoots
	}
	if len(needles) == 0 {
		return Result{}, ErrNoNeedles
	}
	longest := 0
	for _, n := range needles {
		if n.Len() == 0 {
			return Result{}, ErrEmptyNeedle
		}
		longest = max(longest, n.Len())
	}

	s := newScanner(needles, longest, opts)
	defer clear(s.buf)
	for _, root := range roots {
		if err := filepath.WalkDir(root, s.visitor(ctx)); err != nil {
			return s.result(), err
		}
	}
	return s.result(), nil
}

// scanner holds one scan's state. Not safe for concurrent use.
type scanner struct {
	needles []Needle
	overlap int
	maxSize int64
	skip    map[string]struct{}
	onMatch func(string)
	open    func(string) (io.ReadCloser, error)
	buf     []byte
	res     Result
}

func newScanner(needles []Needle, longest int, opts Options) *scanner {
	chunk := opts.ChunkSize
	if chunk <= 0 {
		chunk = defaultChunkSize
	}
	maxSize := opts.MaxFileSize
	if maxSize <= 0 {
		maxSize = DefaultMaxFileSize
	}
	skip := make(map[string]struct{}, len(opts.SkipDirs))
	for _, d := range opts.SkipDirs {
		skip[filepath.Clean(d)] = struct{}{}
	}
	overlap := longest - 1
	return &scanner{
		needles: needles,
		overlap: overlap,
		maxSize: maxSize,
		skip:    skip,
		onMatch: opts.OnMatch,
		open:    openFile,
		buf:     make([]byte, chunk+overlap),
	}
}

// openFile opens path read-only. Reading operator-chosen paths is the
// purpose of this package.
func openFile(path string) (io.ReadCloser, error) {
	return os.Open(path) //nolint:gosec // G304: scanning operator-chosen paths is the feature
}

// visitor adapts visit to [fs.WalkDirFunc].
func (s *scanner) visitor(ctx context.Context) fs.WalkDirFunc {
	return func(path string, d fs.DirEntry, err error) error {
		return s.visit(ctx, path, d, err)
	}
}

// visit handles one walk entry.
func (s *scanner) visit(ctx context.Context, path string, d fs.DirEntry, walkErr error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	if walkErr != nil {
		// Missing root or a directory that could not be listed. WalkDir
		// does not descend into it; keep going with its siblings.
		s.res.Unreadable = append(s.res.Unreadable, path)
		return nil //nolint:nilerr // recorded in Result.Unreadable; the walk continues
	}
	if d.IsDir() {
		if _, skip := s.skip[filepath.Clean(path)]; skip {
			return fs.SkipDir
		}
		return nil
	}
	if !d.Type().IsRegular() {
		// Symlinks, devices, FIFOs and sockets are never opened.
		return nil
	}
	return s.file(path, d)
}

// file scans one regular file.
func (s *scanner) file(path string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		s.res.Unreadable = append(s.res.Unreadable, path)
		return nil //nolint:nilerr // recorded in Result.Unreadable; the walk continues
	}
	if info.Size() > s.maxSize {
		s.res.Oversize = append(s.res.Oversize, path)
		return nil
	}
	f, err := s.open(path)
	if err != nil {
		s.res.Unreadable = append(s.res.Unreadable, path)
		return nil //nolint:nilerr // recorded in Result.Unreadable; the walk continues
	}
	found, err := s.contains(io.LimitReader(f, s.maxSize))
	_ = f.Close()
	switch {
	case errors.Is(err, ErrNeedleUnavailable):
		return err
	case err != nil:
		s.res.Unreadable = append(s.res.Unreadable, path)
		return nil //nolint:nilerr // recorded in Result.Unreadable; the walk continues
	}
	s.res.Scanned++
	if found {
		s.res.Matches = append(s.res.Matches, path)
		if s.onMatch != nil {
			s.onMatch(path)
		}
	}
	return nil
}

// contains reports whether r holds any needle. The shared buffer is
// cleared before returning, so no file bytes outlive the call.
func (s *scanner) contains(r io.Reader) (bool, error) {
	defer clear(s.buf)
	carry := 0
	for {
		n, readErr := io.ReadFull(r, s.buf[carry:])
		window := s.buf[:carry+n]
		found, err := s.anyIn(window)
		if err != nil || found {
			return found, err
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if readErr != nil {
			return false, fmt.Errorf("scan: read: %w", readErr)
		}
		// Keep the tail that could start a value spanning into the
		// next chunk.
		keep := min(s.overlap, len(window))
		copy(s.buf, window[len(window)-keep:])
		carry = keep
	}
}

// anyIn reports whether window contains any needle.
func (s *scanner) anyIn(window []byte) (bool, error) {
	for _, n := range s.needles {
		found := false
		if err := n.Use(func(v []byte) { found = bytes.Contains(window, v) }); err != nil {
			return false, fmt.Errorf("%w: %w", ErrNeedleUnavailable, err)
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// result returns a sorted copy of the accumulated result.
func (s *scanner) result() Result {
	out := Result{
		Matches:    slices.Clone(s.res.Matches),
		Unreadable: slices.Clone(s.res.Unreadable),
		Oversize:   slices.Clone(s.res.Oversize),
		Scanned:    s.res.Scanned,
	}
	slices.Sort(out.Matches)
	slices.Sort(out.Unreadable)
	slices.Sort(out.Oversize)
	return out
}
