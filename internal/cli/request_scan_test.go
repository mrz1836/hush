package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mrz1836/hush/internal/scan"
	"github.com/mrz1836/hush/internal/vault/securebytes"
)

const (
	scanValueA = "scan-test-value-alpha-0123456789"
	scanValueB = "scan-test-value-bravo-9876543210"
)

// scanFixture holds a temp tree with two matching files and one clean
// file. Paths are symlink-resolved (macOS temp dirs sit behind /var).
type scanFixture struct {
	root, hitA, hitB, clean string
}

func newScanFixture(t *testing.T) scanFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := scanFixture{
		root:  root,
		hitA:  filepath.Join(root, "app", "config.json"),
		hitB:  filepath.Join(root, "logs", "deep", "session.log"),
		clean: filepath.Join(root, "notes.txt"),
	}
	for path, content := range map[string]string{
		f.hitA:  `{"token":"` + scanValueA + `"}`,
		f.hitB:  "line\nvalue " + scanValueB + " here\n",
		f.clean: "nothing secret",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	return f
}

// newScanRunner returns a request runner wired for --scan with an
// interactive stdin and stdout.
func newScanRunner(t *testing.T, roots ...string) *requestRunner {
	t.Helper()
	r := newRequestRunner(t)
	r.flags.execProgram = ""
	r.flags.scope = []string{"SCOPE_A", "SCOPE_B"}
	r.flags.scanRoots = roots
	r.deps.stdinIsTTY = func() bool { return true }
	r.stdout = newStream(r.stdoutBuf, true, true)
	return r
}

func (r *requestRunner) claims(t *testing.T) []claimWireRequest {
	t.Helper()
	r.fakeSrv.claimMu.Lock()
	defer r.fakeSrv.claimMu.Unlock()
	out := make([]claimWireRequest, 0, len(r.fakeSrv.claimRequests))
	for _, raw := range r.fakeSrv.claimRequests {
		var c claimWireRequest
		require.NoError(t, json.Unmarshal(raw, &c))
		out = append(out, c)
	}
	return out
}

func TestRequestScan_ValidatorAcceptsScanAlone(t *testing.T) {
	t.Parallel()
	flags, err := runValidator(t, "--scan=/a", "--scan", "/b,with-comma")
	require.NoError(t, err)
	assert.Equal(t, []string{"/a", "/b,with-comma"}, flags.scanRoots)
	assert.Equal(t, modeScan, flags.modeOf())
}

func TestRequestScan_ValidatorRejections(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		args []string
		want error
	}{
		"with exec":   {[]string{"--scan=/a", "--exec=/usr/bin/true"}, errScanWithOtherMode},
		"with format": {[]string{"--scan=/a", "--format=eval"}, errScanWithOtherMode},
		"empty path":  {[]string{"--scan= "}, errScanEmptyPath},
		"no mode":     {nil, errMissingExecOrFormat},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := runValidator(t, tc.args...)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestRequestScan_ValidationStderrIsLocked(t *testing.T) {
	t.Parallel()
	cases := map[error]string{
		errScanWithOtherMode:   "hush: request: --scan cannot be combined with --exec or --format eval\n",
		errScanEmptyPath:       "hush: request: --scan needs a path\n",
		errMissingExecOrFormat: "hush: request: must specify --exec, --format eval or --scan\n",
	}
	for sentinel, want := range cases {
		_, stderr, _, buf := captureStreams()
		emitValidationStderr(stderr, sentinel)
		assert.Equal(t, want, buf.String())
	}
}

func TestRequestScan_SentinelsMapToInputErr(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		errScanWithOtherMode, errScanEmptyPath, errScanNeedsTTY, errScanPathMissing, errScanNoValues,
	} {
		assert.Equal(t, ExitInputErr, mapErr(fmt.Errorf("wrapped: %w", err)), "%v", err)
	}
}

func TestRequestScan_PrintsMatchingPathsOnly(t *testing.T) {
	fx := newScanFixture(t)
	r := newScanRunner(t, fx.root)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte(scanValueA), "SCOPE_B": []byte(scanValueB)})

	require.NoError(t, r.run(t.Context()))

	lines := strings.Split(strings.TrimSpace(r.stdoutBuf.String()), "\n")
	assert.ElementsMatch(t, []string{fx.hitA, fx.hitB}, lines)
	for _, out := range []string{r.stdoutBuf.String(), r.stderrBuf.String()} {
		assert.NotContains(t, out, scanValueA)
		assert.NotContains(t, out, scanValueB)
	}
	assert.Contains(t, r.stderrBuf.String(), "hush: request: scan: 3 file(s) read; 2 contain a copy of a requested secret")
	assert.NotContains(t, r.stderrBuf.String(), "incomplete")
}

func TestRequestScan_ClaimIsLabelledForTheApprover(t *testing.T) {
	fx := newScanFixture(t)
	r := newScanRunner(t, fx.root)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte(scanValueA), "SCOPE_B": []byte(scanValueB)})
	require.NoError(t, r.run(t.Context()))

	claims := r.claims(t)
	require.Len(t, claims, 1)
	assert.Equal(t, "interactive", claims[0].SessionType)
	assert.Equal(t, scanToolName, claims[0].ToolName)
	assert.True(t, strings.HasPrefix(claims[0].CommandPreview, "hush request --scan "), claims[0].CommandPreview)
}

func TestRequestScan_OperatorClaimMetadataIsKept(t *testing.T) {
	fx := newScanFixture(t)
	r := newScanRunner(t, fx.root)
	r.flags.toolName = "my-tool"
	r.flags.commandPreview = "my preview"
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte(scanValueA), "SCOPE_B": []byte(scanValueB)})
	require.NoError(t, r.run(t.Context()))

	claims := r.claims(t)
	require.Len(t, claims, 1)
	assert.Equal(t, "my-tool", claims[0].ToolName)
	assert.Equal(t, "my preview", claims[0].CommandPreview)
}

func TestRequestScan_RefusesWithoutInteractiveTerminalBeforeApproval(t *testing.T) {
	fx := newScanFixture(t)
	cases := map[string]func(r *requestRunner){
		"stdin not a tty":  func(r *requestRunner) { r.deps.stdinIsTTY = func() bool { return false } },
		"stdin seam unset": func(r *requestRunner) { r.deps.stdinIsTTY = nil },
		"stdout not a tty": func(r *requestRunner) { r.stdout = newStream(r.stdoutBuf, false, true) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := newScanRunner(t, fx.root)
			mutate(r)
			err := r.run(t.Context())
			require.ErrorIs(t, err, errScanNeedsTTY)
			assert.Empty(t, r.claims(t), "no claim may be sent")
			assert.Equal(t, requestMsgScanNoTTY+"\n", r.stderrBuf.String())
			assert.Empty(t, r.stdoutBuf.String())
		})
	}
}

func TestRequestScan_MissingPathFailsBeforeApproval(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	r := newScanRunner(t, missing)

	err := r.run(t.Context())
	require.ErrorIs(t, err, errScanPathMissing)
	assert.Empty(t, r.claims(t))
	assert.Contains(t, r.stderrBuf.String(), "not found or not accessible")
}

func TestRequestScan_SymlinkedRootIsResolved(t *testing.T) {
	fx := newScanFixture(t)
	link := filepath.Join(t.TempDir(), "link-to-root")
	require.NoError(t, os.Symlink(fx.root, link))
	r := newScanRunner(t, link)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte(scanValueA), "SCOPE_B": []byte(scanValueB)})

	require.NoError(t, r.run(t.Context()))
	lines := strings.Split(strings.TrimSpace(r.stdoutBuf.String()), "\n")
	assert.ElementsMatch(t, []string{fx.hitA, fx.hitB}, lines)
}

func TestRequestScan_ShortValuesAreSkipped(t *testing.T) {
	fx := newScanFixture(t)
	r := newScanRunner(t, fx.root)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte("short"), "SCOPE_B": []byte(scanValueB)})

	require.NoError(t, r.run(t.Context()))
	assert.Equal(t, fx.hitB, strings.TrimSpace(r.stdoutBuf.String()))
	assert.Contains(t, r.stderrBuf.String(), `skipping "SCOPE_A": value shorter than 8 bytes`)
	assert.NotContains(t, r.stderrBuf.String(), "short\n")
}

func TestRequestScan_AllValuesTooShort(t *testing.T) {
	fx := newScanFixture(t)
	r := newScanRunner(t, fx.root)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte("tiny"), "SCOPE_B": []byte("small")})

	err := r.run(t.Context())
	require.ErrorIs(t, err, errScanNoValues)
	assert.Contains(t, r.stderrBuf.String(), requestMsgScanNoValues)
	assert.Empty(t, r.stdoutBuf.String())
}

func TestRunScan_CancelledContextStillWritesSummary(t *testing.T) {
	fx := newScanFixture(t)
	sb, err := securebytes.New([]byte(scanValueA))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Destroy() })
	stdout, stderr, _, errBuf := captureStreams()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = runScan(ctx, stdout, stderr, []string{"SCOPE_A"}, []string{fx.root}, []*securebytes.SecureBytes{sb})
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, errBuf.String(), "hush: request: scan: 0 file(s) read")
}

func TestScanNeedles_SkipsNilAndUnnamed(t *testing.T) {
	t.Parallel()
	sb, err := securebytes.New([]byte("tiny"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sb.Destroy() })
	_, stderr, _, buf := captureStreams()

	got := scanNeedles(stderr, nil, []*securebytes.SecureBytes{nil, sb})
	assert.Empty(t, got)
	assert.Contains(t, buf.String(), `skipping "": value shorter than 8 bytes`)
}

func TestWriteScanSummary_ListsEverythingNotRead(t *testing.T) {
	t.Parallel()
	unreadable := make([]string, 0, maxScanListed+3)
	for i := range maxScanListed + 3 {
		unreadable = append(unreadable, fmt.Sprintf("/locked/%03d", i))
	}
	_, stderr, _, buf := captureStreams()
	writeScanSummary(stderr, scan.Result{
		Matches:    []string{"/m"},
		Unreadable: unreadable,
		Oversize:   []string{"/big\x1b[31m"},
		Scanned:    7,
	})
	out := buf.String()
	assert.Contains(t, out, "7 file(s) read; 1 contain")
	assert.Contains(t, out, fmt.Sprintf("incomplete; %d path(s) could not be read:", maxScanListed+3))
	assert.Contains(t, out, "  /locked/000\n")
	assert.Contains(t, out, fmt.Sprintf("  /locked/%03d\n", maxScanListed-1))
	assert.NotContains(t, out, fmt.Sprintf("/locked/%03d", maxScanListed))
	assert.Contains(t, out, "  … and 3 more\n")
	assert.Contains(t, out, "incomplete; 1 file(s) larger than 256 MiB were not read:")
	assert.Contains(t, out, `  "/big\x1b[31m"`)
	assert.NotContains(t, out, "\x1b")
}

func TestDisplayPath(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/plain/path with space.txt", displayPath("/plain/path with space.txt"))
	assert.Equal(t, `"/a\nb"`, displayPath("/a\nb"))
	assert.Equal(t, `"/bad\xff"`, displayPath("/bad\xff"))
	assert.Equal(t, "/ünïcødé", displayPath("/ünïcødé"))
}

func TestTruncateUTF8(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "abc", truncateUTF8("abc", 5))
	assert.Equal(t, "ab", truncateUTF8("abcdef", 2))
	// "é" is two bytes; cutting at 2 must not split it.
	assert.Equal(t, "a", truncateUTF8("aéz", 2))
}

func TestWithScanClaimDefaults_PreviewFitsServerCap(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("/very/long/path", 200)
	f := withScanClaimDefaults(requestFlags{scanRoots: []string{long}})
	assert.LessOrEqual(t, len(f.commandPreview), maxScanPreviewLen)
	assert.Equal(t, scanToolName, f.toolName)
}

func TestRequestScan_NeverPrintsValuesEvenWhenFileNamesLookOdd(t *testing.T) {
	fx := newScanFixture(t)
	odd := filepath.Join(fx.root, "odd\x1b[2Jname.txt")
	require.NoError(t, os.WriteFile(odd, []byte(scanValueA), 0o600))
	r := newScanRunner(t, fx.root)
	r.arrangeSuccessFor(map[string][]byte{"SCOPE_A": []byte(scanValueA), "SCOPE_B": []byte(scanValueB)})

	require.NoError(t, r.run(t.Context()))
	out := r.stdoutBuf.String()
	assert.NotContains(t, out, "\x1b")
	assert.Contains(t, out, `odd\x1b[2Jname.txt"`)
	assert.False(t, bytes.Contains(r.stdoutBuf.Bytes(), []byte(scanValueA)))
}

func TestValidateDeliveryMode_ExistingRulesUnchanged(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateDeliveryMode("/bin/x", "", nil))
	require.NoError(t, validateDeliveryMode("", "eval", nil))
	require.ErrorIs(t, validateDeliveryMode("/bin/x", "eval", nil), errExecAndFormatBothSet)
	require.ErrorIs(t, validateDeliveryMode("", "json", nil), errFormatNotEval)
	require.NoError(t, validateDeliveryMode("", "", []string{"/a"}))
}
