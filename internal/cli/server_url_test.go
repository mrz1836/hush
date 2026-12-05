package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServerURL_PrintsURLFromConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	writeServerURLTestConfig(t, dir, configPath)

	var stdout, stderr bytes.Buffer
	err := runServerURL(context.Background(), newStream(&stdout, false, true), newStream(&stderr, false, true), configPath)
	require.NoError(t, err)
	require.Empty(t, stderr.String())
	require.Equal(t, "http://"+testListenAddrInput+"/h/TESTPREFIX12\n", stdout.String())
}

func TestServerURL_SubcommandRegisteredOnRoot(t *testing.T) {
	t.Parallel()
	root := newRootCmd(&outputContext{
		stdout: newStream(&bytes.Buffer{}, false, true),
		stderr: newStream(&bytes.Buffer{}, false, true),
	})
	for _, c := range root.Commands() {
		if c.Use == "server-url" {
			return
		}
	}
	t.Fatalf("`server-url` subcommand not registered on root")
}

// writeServerURLTestConfig writes a minimal valid server config at
// path, using dir as the state dir. t.TempDir's subdir is created at
// 0755 (umask); the config validator requires the audit_log parent dir
// to be 0700.
func writeServerURLTestConfig(t *testing.T, dir, path string) {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	body := buildServerDecodedFromDefaults(serverInputs{
		listenAddr:        testListenAddrInput,
		pathPrefix:        "TESTPREFIX12",
		ownerID:           testOwnerIDInput,
		applicationID:     testApplicationIDIn,
		stateDir:          dir,
		approvalChannelID: "111111111111111111",
		auditChannelID:    "222222222222222222",
		botTokenKeychain:  "hush-discord",
	})
	require.NoError(t, writeConfigTOMLAtomic(path, body))
}

// TestServerURL_ExpandsTildeInDefaultConfigPath covers the default
// --config value, which is the literal "~/.hush/config.toml". Without
// expansion the loader looks for a directory literally named "~".
func TestServerURL_ExpandsTildeInDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	hushDir := filepath.Join(home, ".hush")
	require.NoError(t, os.Mkdir(hushDir, 0o700))
	writeServerURLTestConfig(t, hushDir, filepath.Join(hushDir, "config.toml"))

	var stdout, stderr bytes.Buffer
	err := runServerURL(context.Background(), newStream(&stdout, false, true), newStream(&stderr, false, true), defaultConfigPath())
	require.NoError(t, err)
	require.Empty(t, stderr.String())
	require.Equal(t, "http://"+testListenAddrInput+"/h/TESTPREFIX12\n", stdout.String())
}

func TestServerURL_MissingConfigReportsPathAsGiven(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	var stdout, stderr bytes.Buffer
	err := runServerURL(context.Background(), newStream(&stdout, false, true), newStream(&stderr, false, true), "~/.hush/config.toml")
	require.Error(t, err)
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), `hush: server-url: load config "~/.hush/config.toml"`)
	require.Contains(t, stderr.String(), filepath.Join(home, ".hush", "config.toml"))
}

func TestServerURL_HomeUnresolvable(t *testing.T) {
	t.Setenv("HOME", "")

	var stdout, stderr bytes.Buffer
	err := runServerURL(context.Background(), newStream(&stdout, false, true), newStream(&stderr, false, true), "~/.hush/config.toml")
	require.Error(t, err)
	require.Contains(t, stderr.String(), "hush: server-url: load config")
}
