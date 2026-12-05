//go:build unix

package scan

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_FIFOIsNeverOpened(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))
	hit := filepath.Join(root, "f.txt")
	writeFile(t, hit, valueA)

	done := make(chan Result, 1)
	go func() {
		res, err := Run(t.Context(), []string{root}, needles(valueA), Options{})
		assert.NoError(t, err)
		done <- res
	}()
	select {
	case res := <-done:
		assert.Equal(t, []string{hit}, res.Matches)
		assert.Equal(t, 1, res.Scanned)
	case <-time.After(5 * time.Second):
		t.Fatal("scan blocked on a FIFO")
	}
}

func TestRun_PermissionDeniedIsReportedNotFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	root := t.TempDir()
	lockedFile := filepath.Join(root, "locked.txt")
	lockedDir := filepath.Join(root, "locked-dir")
	open := filepath.Join(root, "open.txt")
	writeFile(t, lockedFile, valueA)
	writeFile(t, filepath.Join(lockedDir, "inner.txt"), valueA)
	writeFile(t, open, valueA)
	require.NoError(t, os.Chmod(lockedFile, 0o000))
	require.NoError(t, os.Chmod(lockedDir, 0o000))
	t.Cleanup(func() {
		_ = os.Chmod(lockedDir, 0o700)
		_ = os.Chmod(lockedFile, 0o600)
	})

	res, err := Run(t.Context(), []string{root}, needles(valueA), Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{open}, res.Matches)
	assert.Equal(t, []string{lockedDir, lockedFile}, res.Unreadable)
	assert.False(t, res.Complete())
}
