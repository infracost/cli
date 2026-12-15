package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAge(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"30d", 30 * 24 * time.Hour},
		{"2w", 2 * 7 * 24 * time.Hour},
		{"24h", 24 * time.Hour},
		{"12h30m", 12*time.Hour + 30*time.Minute},
		{"45m", 45 * time.Minute},
		// d/w only fire on a trailing single-char suffix — anything else
		// must remain valid Go duration syntax so we don't accidentally
		// shadow "24h" type values.
		{"1h", time.Hour},
	}
	for _, c := range cases {
		got, err := ParseAge(c.in)
		require.NoError(t, err, c.in)
		assert.Equal(t, c.want, got, c.in)
	}

	errCases := []string{"", "  ", "garbage", "5x", "-1d", "-30m", "1.5d"}
	for _, in := range errCases {
		_, err := ParseAge(in)
		assert.Error(t, err, in)
	}
}

func TestPrunePluginsKeepsReceipts(t *testing.T) {
	// Redirect Root() to a temp dir across platforms: os.UserCacheDir reads
	// HOME on unix (plus XDG_CACHE_HOME on linux) and LocalAppData on windows.
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", tmp)
	t.Setenv("LocalAppData", tmp)

	dir := PluginsDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "infracost-parser-terraform", "linux_amd64"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, PluginReceiptsDirname), 0o750))
	receipt := filepath.Join(dir, PluginReceiptsDirname, "crossplane.json")
	require.NoError(t, os.WriteFile(receipt, []byte("{}"), 0o600))
	binary := filepath.Join(dir, "infracost-parser-crossplane")
	require.NoError(t, os.WriteFile(binary, []byte("bin"), 0o700))
	sidecar := binary + ".sha256"
	require.NoError(t, os.WriteFile(sidecar, []byte("abc"), 0o600))

	prunePlugins()

	// Legacy nested plugin dir and stale sidecar are swept.
	_, err := os.Stat(filepath.Join(dir, "infracost-parser-terraform"))
	assert.True(t, os.IsNotExist(err), "legacy plugin directory should be pruned")
	_, err = os.Stat(sidecar)
	assert.True(t, os.IsNotExist(err), "sidecar should be pruned")

	// The plugin binary and the receipts directory survive.
	_, err = os.Stat(binary)
	assert.NoError(t, err)
	_, err = os.Stat(receipt)
	assert.NoError(t, err, "receipts must survive cache pruning")
}
