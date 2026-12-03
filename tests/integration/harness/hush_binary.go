//go:build integration

package harness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// hushBinaryBuild caches the hush binary compiled for tests that run the
// real CLI as a separate process. Each test process builds it once into a
// per-process temp dir; later callers reuse it.
//
//nolint:gochecknoglobals // per-process singleton; set once on first use
var hushBinaryBuild struct {
	once sync.Once
	path string
	err  error
}

// BuildHushBinary compiles ./cmd/hush and returns the binary's path. The
// result is cached for the life of the test process, and a build failure
// is sticky, mirroring buildReloadChildBinary.
func BuildHushBinary(t *testing.T) string {
	t.Helper()
	hushBinaryBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "hush-bin-")
		if err != nil {
			hushBinaryBuild.err = fmt.Errorf("harness: mkdir hush binary: %w", err)
			return
		}
		out := filepath.Join(dir, "hush")
		repoRoot, err := harnessRepoRoot()
		if err != nil {
			hushBinaryBuild.err = err
			return
		}
		cmd := exec.Command("go", "build", "-o", out, "./cmd/hush") //nolint:gosec,noctx // fixed build command, run once per test process
		cmd.Dir = repoRoot
		cmd.Stderr = os.Stderr
		if buildErr := cmd.Run(); buildErr != nil {
			hushBinaryBuild.err = fmt.Errorf("harness: build ./cmd/hush: %w", buildErr)
			return
		}
		hushBinaryBuild.path = out
	})
	if hushBinaryBuild.err != nil {
		t.Fatalf("%v", hushBinaryBuild.err)
	}
	return hushBinaryBuild.path
}
