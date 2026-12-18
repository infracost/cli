package plugins

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	pb "github.com/infracost/proto/gen/go/infracost/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubTypedInfoFn returns a queryInfo function reporting the given version
// and plugin type regardless of which binary path is queried.
func stubTypedInfoFn(version string, typ pb.PluginType) func(context.Context, string) (*pb.GetPluginInfoResponse, error) {
	return func(context.Context, string) (*pb.GetPluginInfoResponse, error) {
		return &pb.GetPluginInfoResponse{Version: version, Type: typ}, nil
	}
}

func testArchiveExt() string {
	if runtime.GOOS == "windows" {
		return "zip"
	}
	return "tar.gz"
}

// registryFixture is one fake registry plugin served over httptest: a
// manifest at /plugins/<key>.yaml and its archive for this platform.
type registryFixture struct {
	srv        *httptest.Server
	key        string
	binaryBase string
	content    []byte
	// manifestVersion is mutable so update tests can bump the latest
	// version served without restarting the server.
	manifestVersion string
	official        bool
}

func newRegistryFixture(t *testing.T, key, pluginType, version string) *registryFixture {
	t.Helper()

	f := &registryFixture{
		key:             key,
		binaryBase:      "infracost-" + pluginType + "-" + key,
		content:         []byte("fake-registry-plugin"),
		manifestVersion: version,
	}

	ext := testArchiveExt()
	archiveDir := t.TempDir()
	archivePath := createPluginArchive(t, archiveDir, "archive."+ext, pluginBinaryName(f.binaryBase), f.content)
	archiveData, err := os.ReadFile(archivePath)
	require.NoError(t, err)
	archiveSHA := fileSHA256(t, archivePath)

	mux := http.NewServeMux()
	mux.HandleFunc("/plugins/"+key+".yaml", func(w http.ResponseWriter, _ *http.Request) {
		manifest := fmt.Sprintf(`apiVersion: plugins.infracost.io/v1
kind: Plugin
name: %s
type: %s
shortDescription: test plugin
homepage: https://example.com/%s
maintainers: [tester]
official: %v
version: %s
platforms:
  - os: %s
    arch: %s
    uri: %s/dl/%s/archive.%s
    sha256: %s
versionedURITemplate: %s/dl/{version}/archive.{ext}
`, key, pluginType, key, f.official, f.manifestVersion, runtime.GOOS, runtime.GOARCH, f.srv.URL, f.manifestVersion, ext, archiveSHA, f.srv.URL)
		_, _ = w.Write([]byte(manifest))
	})
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			_, _ = w.Write([]byte(archiveSHA + "  archive." + ext + "\n"))
			return
		}
		_, _ = w.Write(archiveData)
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func TestFetchManifest(t *testing.T) {
	t.Run("valid manifest", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		m, err := fetchManifest(context.Background(), f.srv.URL, "crossplane")
		require.NoError(t, err)
		assert.Equal(t, "crossplane", m.Name)
		assert.Equal(t, pluginTypeParser, m.Type)
		assert.Equal(t, "v0.1.0", m.Version)
		assert.Equal(t, "infracost-parser-crossplane", m.binaryBaseName())
		require.Len(t, m.Platforms, 1)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		_, err := fetchManifest(context.Background(), srv.URL, "nope")
		assert.ErrorContains(t, err, "not found in registry")
	})

	t.Run("malformed yaml", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("::::not yaml"))
		}))
		defer srv.Close()

		_, err := fetchManifest(context.Background(), srv.URL, "bad")
		assert.ErrorContains(t, err, "failed to parse plugin manifest")
	})

	t.Run("name mismatch", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("name: other\ntype: parser\nversion: v1\nplatforms: [{os: linux, arch: amd64, uri: u, sha256: s}]"))
		}))
		defer srv.Close()

		_, err := fetchManifest(context.Background(), srv.URL, "mine")
		assert.ErrorContains(t, err, "does not match requested plugin")
	})

	t.Run("unknown type", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("name: x\ntype: wizard\nversion: v1\nplatforms: [{os: linux, arch: amd64, uri: u, sha256: s}]"))
		}))
		defer srv.Close()

		_, err := fetchManifest(context.Background(), srv.URL, "x")
		assert.ErrorContains(t, err, "unknown plugin type")
	})

	t.Run("unsafe key refused before any request", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("server should not be contacted for an invalid key")
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		_, err := fetchManifest(context.Background(), srv.URL, "../../etc/passwd")
		assert.ErrorContains(t, err, "invalid plugin name")
	})
}

func TestManifestVersionedURI(t *testing.T) {
	m := &Manifest{
		Name:                 "crossplane",
		Version:              "v0.2.0",
		VersionedURITemplate: "https://example.com/{version}/plugin_{version}_{os}_{arch}.{ext}",
	}
	uri, err := m.versionedURI("v0.1.0", "linux", "arm64")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/v0.1.0/plugin_v0.1.0_linux_arm64.tar.gz", uri)

	uri, err = m.versionedURI("v0.1.0", "windows", "amd64")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/v0.1.0/plugin_v0.1.0_windows_amd64.zip", uri)

	m.VersionedURITemplate = ""
	_, err = m.versionedURI("v0.1.0", "linux", "amd64")
	assert.ErrorContains(t, err, "only publishes version v0.2.0")
}

func TestInstallFromRegistry(t *testing.T) {
	t.Run("installs binary and writes receipt", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		require.NoError(t, err)
		assert.Equal(t, "v0.1.0", resolved.Version)
		assert.False(t, resolved.Pinned)

		path, err := cfg.InstallResolved(context.Background(), resolved)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, pluginBinaryName("infracost-parser-crossplane")), path)

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, f.content, data)

		receipt, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		assert.Equal(t, "crossplane", receipt.Key)
		assert.Equal(t, "v0.1.0", receipt.Version)
		assert.Equal(t, "infracost-parser-crossplane", receipt.Binary)
		assert.False(t, receipt.Pinned)
		assert.False(t, receipt.Official)
	})

	t.Run("sha mismatch fails", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		require.NoError(t, err)
		resolved.SHA256 = strings.Repeat("0", 64)

		_, err = cfg.InstallResolved(context.Background(), resolved)
		assert.ErrorContains(t, err, "SHA256 mismatch")

		receipt, rerr := readReceipt(dir, "crossplane")
		require.NoError(t, rerr)
		assert.Nil(t, receipt, "no receipt should be written for a failed install")
	})

	t.Run("missing platform fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("name: x\ntype: parser\nversion: v1\nplatforms: [{os: plan9, arch: mips, uri: u, sha256: s}]"))
		}))
		defer srv.Close()

		cfg := &Config{Cache: t.TempDir(), RegistryURL: srv.URL}
		_, err := cfg.ResolveRegistryInstall(context.Background(), "x", "")
		assert.ErrorContains(t, err, "no release for "+runtime.GOOS+"/"+runtime.GOARCH)
	})

	t.Run("type mismatch aborts install", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		// The manifest says parser, but the binary reports provider.
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PROVIDER)}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		require.NoError(t, err)
		_, err = cfg.InstallResolved(context.Background(), resolved)
		assert.ErrorContains(t, err, "refusing to install")

		assert.False(t, flatPluginBinaryExists(filepath.Join(dir, pluginBinaryName("infracost-parser-crossplane"))))
	})

	t.Run("binary that does not respond aborts install", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: func(context.Context, string) (*pb.GetPluginInfoResponse, error) {
			return nil, fmt.Errorf("exec format error")
		}}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		require.NoError(t, err)
		_, err = cfg.InstallResolved(context.Background(), resolved)
		assert.ErrorContains(t, err, "does not respond like an Infracost plugin")
	})

	t.Run("built-in key refused", func(t *testing.T) {
		f := newRegistryFixture(t, "terraform", pluginTypeParser, "v0.1.0")
		cfg := &Config{Cache: t.TempDir(), RegistryURL: f.srv.URL}

		_, err := cfg.ResolveRegistryInstall(context.Background(), "terraform", "")
		assert.ErrorContains(t, err, "built-in plugin")
	})

	t.Run("manually dropped binary without receipt refused", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		manual := filepath.Join(dir, pluginBinaryName("infracost-parser-crossplane"))
		require.NoError(t, os.WriteFile(manual, []byte("my dev build"), 0o700))

		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL}
		_, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		assert.ErrorContains(t, err, "not installed from the registry")
	})

	t.Run("plugin dir override refused", func(t *testing.T) {
		cfg := &Config{Dir: t.TempDir()}
		_, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		assert.ErrorContains(t, err, "INFRACOST_CLI_PLUGIN_DIR")
	})
}

func TestInstallFromRegistry_VersionPin(t *testing.T) {
	t.Run("explicit older version uses template and sidecar sha", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.2.0")
		dir := t.TempDir()
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "v0.1.0")
		require.NoError(t, err)
		assert.Equal(t, "v0.1.0", resolved.Version)
		assert.True(t, resolved.Pinned)
		assert.Contains(t, resolved.URI, "/dl/v0.1.0/")

		_, err = cfg.InstallResolved(context.Background(), resolved)
		require.NoError(t, err)

		receipt, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		assert.True(t, receipt.Pinned)
		assert.Equal(t, "v0.1.0", receipt.Version)
	})

	t.Run("explicit version matching manifest pins without template", func(t *testing.T) {
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.2.0")
		cfg := &Config{Cache: t.TempDir(), RegistryURL: f.srv.URL}

		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "v0.2.0")
		require.NoError(t, err)
		assert.True(t, resolved.Pinned)
		assert.Equal(t, "v0.2.0", resolved.Version)
	})

	t.Run("explicit version without template errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "name: x\ntype: parser\nversion: v2\nplatforms: [{os: %s, arch: %s, uri: u, sha256: s}]", runtime.GOOS, runtime.GOARCH)
		}))
		defer srv.Close()

		cfg := &Config{Cache: t.TempDir(), RegistryURL: srv.URL}
		_, err := cfg.ResolveRegistryInstall(context.Background(), "x", "v1")
		assert.ErrorContains(t, err, "does not support installing other versions")
	})
}

func TestUninstallRegistryPlugin(t *testing.T) {
	installCrossplane := func(t *testing.T) (*Config, string) {
		t.Helper()
		f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
		dir := t.TempDir()
		cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}
		resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
		require.NoError(t, err)
		path, err := cfg.InstallResolved(context.Background(), resolved)
		require.NoError(t, err)
		return cfg, path
	}

	t.Run("removes binary and receipt", func(t *testing.T) {
		cfg, path := installCrossplane(t)

		receipt, err := cfg.UninstallRegistryPlugin("crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		assert.Equal(t, "v0.1.0", receipt.Version)

		assert.False(t, flatPluginBinaryExists(path))
		got, err := readReceipt(cfg.PluginDir(), "crossplane")
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("refuses built-in plugins", func(t *testing.T) {
		cfg := &Config{Cache: t.TempDir()}
		_, err := cfg.UninstallRegistryPlugin("terraform")
		assert.ErrorContains(t, err, "cannot be uninstalled")
	})

	t.Run("refuses manually installed binaries", func(t *testing.T) {
		dir := t.TempDir()
		manual := filepath.Join(dir, pluginBinaryName("infracost-parser-custom"))
		require.NoError(t, os.WriteFile(manual, []byte("dev build"), 0o700))

		cfg := &Config{Cache: dir}
		_, err := cfg.UninstallRegistryPlugin("custom")
		assert.ErrorContains(t, err, "not installed from the registry")
	})

	t.Run("unknown plugin errors", func(t *testing.T) {
		cfg := &Config{Cache: t.TempDir()}
		_, err := cfg.UninstallRegistryPlugin("ghost")
		assert.ErrorContains(t, err, "not installed")
	})

	t.Run("plugin dir override refused", func(t *testing.T) {
		cfg := &Config{Dir: t.TempDir()}
		_, err := cfg.UninstallRegistryPlugin("crossplane")
		assert.ErrorContains(t, err, "INFRACOST_CLI_PLUGIN_DIR")
	})
}

func TestUpdatePlugins_Registry(t *testing.T) {
	srv, _ := newRequiredPluginsServer(t)

	f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
	dir := t.TempDir()
	cfg := &Config{Cache: dir, BaseURL: srv.URL, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}

	resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
	require.NoError(t, err)
	path, err := cfg.InstallResolved(context.Background(), resolved)
	require.NoError(t, err)
	before, err := os.Stat(path)
	require.NoError(t, err)

	t.Run("same version is left alone", func(t *testing.T) {
		require.NoError(t, cfg.UpdatePlugins(context.Background()))
		after, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, before.ModTime(), after.ModTime())
	})

	t.Run("newer manifest version reinstalls and updates receipt", func(t *testing.T) {
		f.manifestVersion = "v0.2.0"
		require.NoError(t, cfg.UpdatePlugins(context.Background()))

		receipt, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		assert.Equal(t, "v0.2.0", receipt.Version)
	})

	t.Run("pinned receipt is held", func(t *testing.T) {
		receipt, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		receipt.Pinned = true
		receipt.Version = "v0.0.9"
		require.NoError(t, writeReceipt(dir, *receipt))

		f.manifestVersion = "v0.3.0"
		require.NoError(t, cfg.UpdatePlugins(context.Background()))

		held, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, held)
		assert.Equal(t, "v0.0.9", held.Version, "pinned plugin must not be updated")
	})

	t.Run("registry failure does not fail required plugin updates", func(t *testing.T) {
		receipt, err := readReceipt(dir, "crossplane")
		require.NoError(t, err)
		require.NotNil(t, receipt)
		receipt.Pinned = false
		require.NoError(t, writeReceipt(dir, *receipt))

		f.srv.Close()
		err = cfg.UpdatePlugins(context.Background())
		require.Error(t, err)
		assert.ErrorContains(t, err, "crossplane")
	})
}

func TestRegistryVersionNewer(t *testing.T) {
	assert.True(t, registryVersionNewer("v0.2.0", "v0.1.0"))
	assert.False(t, registryVersionNewer("v0.1.0", "v0.1.0"))
	assert.False(t, registryVersionNewer("v0.1.0", "v0.2.0"))
	// Non-semver falls back to inequality.
	assert.True(t, registryVersionNewer("build-7", "build-6"))
	assert.False(t, registryVersionNewer("build-7", "build-7"))
}

func TestList_RegistrySource(t *testing.T) {
	f := newRegistryFixture(t, "crossplane", pluginTypeParser, "v0.1.0")
	dir := t.TempDir()
	cfg := &Config{Cache: dir, RegistryURL: f.srv.URL, queryInfoFn: stubTypedInfoFn("v0.1.0", pb.PluginType_PARSER)}

	resolved, err := cfg.ResolveRegistryInstall(context.Background(), "crossplane", "")
	require.NoError(t, err)
	_, err = cfg.InstallResolved(context.Background(), resolved)
	require.NoError(t, err)

	// A manually dropped binary alongside it.
	manual := filepath.Join(dir, pluginBinaryName("infracost-parser-handmade"))
	require.NoError(t, os.WriteFile(manual, []byte("binary"), 0o700))

	items := cfg.List()

	var registryItem, manualItem *ListItem
	for i := range items {
		switch items[i].Key {
		case "crossplane":
			registryItem = &items[i]
		case pluginBinaryName("infracost-parser-handmade"):
			manualItem = &items[i]
		}
	}

	require.NotNil(t, registryItem, "registry-installed plugin should be listed")
	assert.Equal(t, SourceRegistry, registryItem.Source)
	assert.Equal(t, pluginTypeParser, registryItem.Type)
	// The fake binary can't be spawned, so the version comes from the receipt.
	assert.Equal(t, "v0.1.0", registryItem.Version)
	assert.False(t, registryItem.Required)

	require.NotNil(t, manualItem, "manually dropped plugin should be listed")
	assert.Equal(t, SourceManual, manualItem.Source)

	// Builtin entries are marked as such.
	assert.Equal(t, SourceBuiltin, items[0].Source)

	// The receipts directory itself must never show up as a plugin.
	for _, item := range items {
		assert.NotContains(t, item.Path, receiptsDirName+string(filepath.Separator)+"crossplane")
		assert.NotEqual(t, receiptsDirName, item.Key)
	}
}

func TestDiscoverSkipsReceiptsDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, writeReceipt(dir, Receipt{Key: "crossplane", Type: pluginTypeParser, Binary: "infracost-parser-crossplane", Version: "v0.1.0"}))

	m := NewManager(ManagerOptions{Dir: dir, SkipInstall: true})
	defer m.Close()

	parsers, err := m.LoadParserPlugins(context.Background())
	require.NoError(t, err)
	assert.Empty(t, parsers, "receipts directory must not be dialed as a plugin")
}

func TestReceiptsRoundTrip(t *testing.T) {
	dir := t.TempDir()

	r, err := readReceipt(dir, "missing")
	require.NoError(t, err)
	assert.Nil(t, r)

	require.NoError(t, writeReceipt(dir, Receipt{Key: "b", Type: pluginTypeParser, Binary: "infracost-parser-b", Version: "v1"}))
	require.NoError(t, writeReceipt(dir, Receipt{Key: "a", Type: pluginTypeProvider, Binary: "infracost-provider-a", Version: "v2"}))

	got, err := readReceipt(dir, "a")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, receiptAPIVersion, got.APIVersion)
	assert.Equal(t, "infracost-provider-a", got.Binary)

	all, err := listReceipts(dir)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, "a", all[0].Key, "receipts are sorted by key")
	assert.Equal(t, "b", all[1].Key)

	// Corrupt receipts are skipped, not fatal.
	require.NoError(t, os.WriteFile(filepath.Join(dir, receiptsDirName, "broken.json"), []byte("{"), 0o600))
	all, err = listReceipts(dir)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	require.NoError(t, deleteReceipt(dir, "a"))
	require.NoError(t, deleteReceipt(dir, "a"), "deleting a missing receipt is not an error")
	all, err = listReceipts(dir)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "b", all[0].Key)
}
