package plugins

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/infracost/cli/pkg/logging"
	"gopkg.in/yaml.v3"
)

// DefaultRegistryURL is the community plugin registry: a git repository of
// reviewed plugin manifests served as raw files over plain HTTPS, so
// enterprises can mirror it (and the artifacts it points to) internally and
// override via INFRACOST_CLI_PLUGIN_REGISTRY_URL.
const DefaultRegistryURL = "https://raw.githubusercontent.com/haarchri/infracost-plugins/main"

// maxManifestSize caps a registry manifest read (1 MB) so a misbehaving
// registry host can't balloon memory.
const maxManifestSize = 1 << 20

// registryKeyRE constrains plugin keys to a safe slug: keys are interpolated
// into registry URLs and receipt filenames, so anything path-like is refused
// before it reaches either.
var registryKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Manifest is one plugin's entry in the registry: where its prebuilt
// archives live per platform and how the latest version is pinned.
type Manifest struct {
	APIVersion       string             `yaml:"apiVersion"`
	Kind             string             `yaml:"kind"`
	Name             string             `yaml:"name"`
	Type             string             `yaml:"type"`
	ShortDescription string             `yaml:"shortDescription"`
	Homepage         string             `yaml:"homepage"`
	Maintainers      []string           `yaml:"maintainers"`
	Official         bool               `yaml:"official"`
	Version          string             `yaml:"version"`
	Platforms        []ManifestPlatform `yaml:"platforms"`

	// VersionedURITemplate, when set, lets `install key@version` fetch
	// versions other than the manifest-pinned one. Placeholders: {version},
	// {os}, {arch}, {ext} (tar.gz, or zip on windows). The checksum for a
	// templated artifact comes from its <uri>.sha256 sidecar.
	VersionedURITemplate string `yaml:"versionedURITemplate"`
}

// ManifestPlatform pins one platform's archive location and checksum for the
// manifest's Version.
type ManifestPlatform struct {
	OS     string `yaml:"os"`
	Arch   string `yaml:"arch"`
	URI    string `yaml:"uri"`
	SHA256 string `yaml:"sha256"`
}

func manifestURL(registryURL, key string) string {
	return fmt.Sprintf("%s/plugins/%s.yaml", strings.TrimRight(registryURL, "/"), key)
}

// fetchManifest downloads and validates the registry manifest for key.
func fetchManifest(ctx context.Context, registryURL, key string) (*Manifest, error) {
	if !registryKeyRE.MatchString(key) {
		return nil, fmt.Errorf("invalid plugin name %q: names are lowercase letters, digits and dashes", key)
	}

	rawURL := manifestURL(registryURL, key)
	logging.Debugf("fetching plugin manifest from %s", rawURL)

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil) //nolint:gosec // G107: URL is from the trusted registry base URL
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	resp, err := pluginHTTPClient.Do(req) //nolint:gosec // G704: request originates from the registry base URL
	if err != nil {
		return nil, fmt.Errorf("failed to reach plugin registry: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("plugin %q not found in registry %s", key, registryURL)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status from plugin registry: %s", resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize))
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin manifest: %w", err)
	}

	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("failed to parse plugin manifest for %q: %w", key, err)
	}
	if err := m.validate(key); err != nil {
		return nil, fmt.Errorf("invalid plugin manifest for %q: %w", key, err)
	}
	return &m, nil
}

func (m *Manifest) validate(key string) error {
	if m.Name != key {
		return fmt.Errorf("manifest name %q does not match requested plugin %q", m.Name, key)
	}
	if m.Type != pluginTypeParser && m.Type != pluginTypeProvider {
		return fmt.Errorf("unknown plugin type %q (want %q or %q)", m.Type, pluginTypeParser, pluginTypeProvider)
	}
	if m.Version == "" {
		return fmt.Errorf("missing version")
	}
	if len(m.Platforms) == 0 {
		return fmt.Errorf("no platforms listed")
	}
	for _, p := range m.Platforms {
		if p.OS == "" || p.Arch == "" || p.URI == "" || p.SHA256 == "" {
			return fmt.Errorf("platform entries need os, arch, uri and sha256 (got os=%q arch=%q)", p.OS, p.Arch)
		}
	}
	return nil
}

// binaryBaseName derives the on-disk binary name (without .exe) from the
// manifest. Derived rather than declared so a manifest can't claim another
// plugin's binary name.
func (m *Manifest) binaryBaseName() string {
	return "infracost-" + m.Type + "-" + m.Name
}

// platformFor returns the archive pinned for goos/goarch.
func (m *Manifest) platformFor(goos, goarch string) (*ManifestPlatform, error) {
	for i := range m.Platforms {
		if m.Platforms[i].OS == goos && m.Platforms[i].Arch == goarch {
			return &m.Platforms[i], nil
		}
	}
	return nil, fmt.Errorf("plugin %q has no release for %s/%s", m.Name, goos, goarch)
}

// versionedURI expands VersionedURITemplate for an explicit-version install.
func (m *Manifest) versionedURI(version, goos, goarch string) (string, error) {
	if m.VersionedURITemplate == "" {
		return "", fmt.Errorf("plugin %q only publishes version %s through the registry — it does not support installing other versions", m.Name, m.Version)
	}
	ext := "tar.gz"
	if goos == "windows" {
		ext = "zip"
	}
	r := strings.NewReplacer(
		"{version}", version,
		"{os}", goos,
		"{arch}", goarch,
		"{ext}", ext,
	)
	return r.Replace(m.VersionedURITemplate), nil
}
