// Package cli — `hush request --scan`: find plaintext copies of vaulted
// secrets on this machine.
//
// --scan is a third delivery mode of `hush request`. It rides the same
// signed claim and human approval as --exec and --format eval; only the
// delivery differs. The fetched values stay inside their SecureBytes and
// are lent to internal/scan one comparison at a time. stdout gets one
// matching file path per line; stderr gets the summary, including every
// path that could not be read, so an empty result is never a silent
// false "clean". Values, offsets and matched text are never printed.
//
// The mode refuses to run unless stdin and stdout are both interactive
// terminals, and checks that every path exists, before the keychain is
// read or any approval is requested.
package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mrz1836/hush/internal/scan"
	"github.com/mrz1836/hush/internal/vault/securebytes"
)

const (
	// modeScan is the delivery-mode name returned by requestFlags.modeOf.
	modeScan = "scan"

	// minScanValueLen is the shortest value --scan searches for. A
	// shorter value would match unrelated files; it is skipped with a
	// stderr note instead.
	minScanValueLen = 8

	// scanToolName is the tool_name shown to the approver when the
	// operator did not pass --tool (server cap: 64 bytes).
	scanToolName = "hush-scan"

	// maxScanPreviewLen keeps the generated command preview inside the
	// server's 1024-byte cap.
	maxScanPreviewLen = 1024

	// maxScanListed bounds each per-path list in the stderr summary.
	maxScanListed = 100
)

// Locked stderr literals for --scan.
const (
	requestMsgScanNoTTY         = "hush: request: --scan requires an interactive terminal on stdin and stdout"
	requestMsgScanPathFmt       = "hush: request: --scan path %q not found or not accessible"
	requestMsgScanShortFmt      = "hush: request: scan: skipping %q: value shorter than %d bytes would match unrelated files"
	requestMsgScanNoValues      = "hush: request: scan: no value long enough to search for"
	requestMsgScanSummaryFmt    = "hush: request: scan: %d file(s) read; %d contain a copy of a requested secret"
	requestMsgScanUnreadableFmt = "hush: request: scan: incomplete; %d path(s) could not be read:"
	requestMsgScanOversizeFmt   = "hush: request: scan: incomplete; %d file(s) larger than %d MiB were not read:"
	requestMsgScanMoreFmt       = "  … and %d more"
)

// validateDeliveryMode enforces exactly one of --exec, --format eval
// and --scan. Pure: no I/O.
func validateDeliveryMode(execProgram, formatMode string, scanRoots []string) error {
	if len(scanRoots) > 0 {
		return validateScanMode(execProgram, formatMode, scanRoots)
	}
	switch {
	case execProgram == "" && formatMode == "":
		return errMissingExecOrFormat
	case execProgram != "" && formatMode != "":
		return errExecAndFormatBothSet
	case formatMode != "" && formatMode != formatModeEval:
		return errFormatNotEval
	}
	return nil
}

// validateScanMode checks the --scan-specific input rules. Pure: no I/O.
func validateScanMode(execProgram, formatMode string, roots []string) error {
	if execProgram != "" || formatMode != "" {
		return errScanWithOtherMode
	}
	for _, r := range roots {
		if strings.TrimSpace(r) == "" {
			return errScanEmptyPath
		}
	}
	return nil
}

// preflightScan fails fast — before the keychain, the claim or any
// approval — when --scan cannot run. It returns the roots with
// symbolic links resolved, because the walk itself never follows links
// (a root such as /tmp on macOS is a link).
func preflightScan(deps requestDeps, stdout, stderr *Stream, roots []string) ([]string, error) {
	if deps.stdinIsTTY == nil || !deps.stdinIsTTY() || !stdout.IsTTY() {
		_ = stderr.WriteText(requestMsgScanNoTTY)
		return nil, errScanNeedsTTY
	}
	resolved := make([]string, 0, len(roots))
	for _, root := range roots {
		r, err := filepath.EvalSymlinks(root)
		if err == nil {
			_, err = os.Stat(r)
		}
		if err != nil {
			_ = stderr.WriteText(requestMsgScanPathFmt, root)
			return nil, fmt.Errorf("%w: %w", errScanPathMissing, err)
		}
		resolved = append(resolved, r)
	}
	return resolved, nil
}

// withScanClaimDefaults labels the claim as a scan for the approver
// when the operator did not set --tool or --command.
func withScanClaimDefaults(f requestFlags) requestFlags {
	if f.toolName == "" {
		f.toolName = scanToolName
	}
	if f.commandPreview == "" {
		preview := "hush request --scan " + strings.Join(f.scanRoots, " ")
		f.commandPreview = truncateUTF8(preview, maxScanPreviewLen)
	}
	return f
}

// runScan searches roots for literal copies of the fetched values.
// Matching paths go to stdout as they are found; the summary goes to
// stderr.
func runScan(
	ctx context.Context,
	stdout, stderr *Stream,
	scope, roots []string,
	secrets []*securebytes.SecureBytes,
) error {
	needles := scanNeedles(stderr, scope, secrets)
	if len(needles) == 0 {
		_ = stderr.WriteText(requestMsgScanNoValues)
		return errScanNoValues
	}
	res, err := scan.Run(ctx, roots, needles, scan.Options{
		SkipDirs: scan.DefaultSkipDirs(),
		OnMatch:  func(p string) { _ = stdout.WriteText("%s", displayPath(p)) },
	})
	writeScanSummary(stderr, res)
	if err != nil {
		return fmt.Errorf("hush/cli: request: scan: %w", err)
	}
	return nil
}

// scanNeedles returns the values long enough to search for, noting each
// skipped scope name on stderr.
func scanNeedles(stderr *Stream, scope []string, secrets []*securebytes.SecureBytes) []scan.Needle {
	out := make([]scan.Needle, 0, len(secrets))
	for i, sb := range secrets {
		if sb == nil {
			continue
		}
		if sb.Len() < minScanValueLen {
			name := ""
			if i < len(scope) {
				name = scope[i]
			}
			_ = stderr.WriteText(requestMsgScanShortFmt, name, minScanValueLen)
			continue
		}
		out = append(out, sb)
	}
	return out
}

// writeScanSummary writes the counts and every path that was not read.
func writeScanSummary(stderr *Stream, res scan.Result) {
	_ = stderr.WriteText(requestMsgScanSummaryFmt, res.Scanned, len(res.Matches))
	if len(res.Unreadable) > 0 {
		_ = stderr.WriteText(requestMsgScanUnreadableFmt, len(res.Unreadable))
		writeScanPaths(stderr, res.Unreadable)
	}
	if len(res.Oversize) > 0 {
		_ = stderr.WriteText(requestMsgScanOversizeFmt, len(res.Oversize), scan.DefaultMaxFileSize>>20)
		writeScanPaths(stderr, res.Oversize)
	}
}

// writeScanPaths lists up to maxScanListed paths, then a remainder count.
func writeScanPaths(stderr *Stream, paths []string) {
	for i, p := range paths {
		if i == maxScanListed {
			_ = stderr.WriteText(requestMsgScanMoreFmt, len(paths)-maxScanListed)
			return
		}
		_ = stderr.WriteText("  %s", displayPath(p))
	}
}

// displayPath quotes a path that holds control characters or invalid
// UTF-8, so a hostile file name cannot drive the terminal.
func displayPath(p string) string {
	if !utf8.ValidString(p) || strings.IndexFunc(p, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.Quote(p)
	}
	return p
}

// truncateUTF8 cuts s to at most limit bytes without splitting a rune.
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
