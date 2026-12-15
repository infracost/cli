package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/infracost/cli/pkg/logging"
	pb "github.com/infracost/proto/gen/go/infracost/plugin"
)

// RegistryInstall is a fully resolved registry install: everything needed to
// download and verify one plugin at one version on this platform. Resolution
// is separated from installation so the command layer can show the manifest
// (maintainer, source, version) and ask for confirmation in between.
type RegistryInstall struct {
	Manifest *Manifest
	Version  string
	URI      string
	SHA256   string
	Pinned   bool
}

// ResolveRegistryInstall fetches the registry manifest for key and resolves
// the artifact to install. wantVersion may be empty for the manifest's
// (latest) version; an explicit version marks the install as pinned, which
// excludes it from `plugin update`.
func (c *Config) ResolveRegistryInstall(ctx context.Context, key, wantVersion string) (*RegistryInstall, error) {
	if err := c.registryManagedModeErr("installs"); err != nil {
		return nil, err
	}

	manifest, err := fetchManifest(ctx, c.registryURL(), key)
	if err != nil {
		return nil, err
	}

	binaryBase := manifest.binaryBaseName()
	for _, required := range requiredPlugins {
		if required.Name == binaryBase {
			return nil, fmt.Errorf("%q is a built-in plugin managed automatically by the CLI; it cannot be installed from the registry", key)
		}
	}

	binaryPath := filepath.Join(c.PluginDir(), pluginBinaryName(binaryBase))
	if flatPluginBinaryExists(binaryPath) {
		receipt, err := readReceipt(c.PluginDir(), key)
		if err != nil {
			return nil, err
		}
		if receipt == nil {
			return nil, fmt.Errorf("a plugin binary already exists at %s but was not installed from the registry — remove it first if you want the registry-managed version", binaryPath)
		}
	}

	return c.resolveFromManifest(ctx, manifest, wantVersion)
}

// resolveFromManifest picks this platform's artifact for wantVersion ("" =
// the manifest version). The manifest version uses the registry-pinned URI
// and checksum; any other version expands the manifest's URI template and
// verifies against the artifact's .sha256 sidecar — the same trust model as
// first-party plugin downloads.
func (c *Config) resolveFromManifest(ctx context.Context, manifest *Manifest, wantVersion string) (*RegistryInstall, error) {
	r := &RegistryInstall{
		Manifest: manifest,
		Version:  manifest.Version,
		Pinned:   wantVersion != "",
	}

	if wantVersion == "" || wantVersion == manifest.Version {
		platform, err := manifest.platformFor(runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return nil, err
		}
		r.URI = platform.URI
		r.SHA256 = platform.SHA256
		return r, nil
	}

	uri, err := manifest.versionedURI(wantVersion, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}
	sha, err := fetchSHA256(ctx, uri+".sha256")
	if err != nil {
		return nil, fmt.Errorf("failed to fetch checksum for %s %s: %w", manifest.Name, wantVersion, err)
	}
	r.Version = wantVersion
	r.URI = uri
	r.SHA256 = sha
	return r, nil
}

// InstallResolved downloads and installs a resolved registry plugin, checks
// that the extracted binary really is a plugin of the manifest's type, and
// records a receipt so list/update/uninstall can manage it. Returns the
// installed binary path.
func (c *Config) InstallResolved(ctx context.Context, r *RegistryInstall) (string, error) {
	if err := c.registryManagedModeErr("installs"); err != nil {
		return "", err
	}

	manifest := r.Manifest
	binaryBase := manifest.binaryBaseName()
	binaryPath := filepath.Join(c.PluginDir(), pluginBinaryName(binaryBase))

	queryInfo := c.queryInfoFn
	if queryInfo == nil {
		queryInfo = queryPluginInfo
	}

	err := installArtifact(ctx, artifactInstall{
		URL:        r.URI,
		SHA256:     r.SHA256,
		EntryName:  binaryBase,
		BinaryPath: binaryPath,
		Display:    manifest.Name,
		Version:    r.Version,
		Verify: func(ctx context.Context, tmpBinary string) error {
			ctx, cancel := context.WithTimeout(ctx, queryPluginInfoTimeout)
			defer cancel()
			info, err := queryInfo(ctx, tmpBinary)
			if err != nil {
				return fmt.Errorf("the downloaded %q binary does not respond like an Infracost plugin: %w", manifest.Name, err)
			}
			if got := pluginTypeName(info.GetType()); got != manifest.Type {
				return fmt.Errorf("plugin %q reports type %q but the registry manifest declares %q — refusing to install", manifest.Name, got, manifest.Type)
			}
			return nil
		},
	})
	if err != nil {
		return "", err
	}

	receipt := Receipt{
		Key:         manifest.Name,
		Type:        manifest.Type,
		Binary:      binaryBase,
		Version:     r.Version,
		Pinned:      r.Pinned,
		Official:    manifest.Official,
		RegistryURL: c.registryURL(),
		URI:         r.URI,
		SHA256:      r.SHA256,
		InstalledAt: time.Now().UTC(),
	}
	if err := writeReceipt(c.PluginDir(), receipt); err != nil {
		return "", err
	}

	logging.Infof("installed registry plugin %q version %s to %s", manifest.Name, r.Version, binaryPath)
	return binaryPath, nil
}

// UninstallRegistryPlugin removes a registry-installed plugin's binary and
// receipt. Built-in plugins and manually dropped binaries are refused.
// Returns the removed plugin's receipt for user-facing output.
func (c *Config) UninstallRegistryPlugin(key string) (*Receipt, error) {
	if err := c.registryManagedModeErr("uninstalls"); err != nil {
		return nil, err
	}

	for _, required := range requiredPlugins {
		if required.Key == key {
			return nil, fmt.Errorf("%q is a built-in plugin managed automatically by the CLI and cannot be uninstalled", key)
		}
	}

	dir := c.PluginDir()
	receipt, err := readReceipt(dir, key)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		for _, typ := range []string{pluginTypeParser, pluginTypeProvider} {
			path := filepath.Join(dir, pluginBinaryName("infracost-"+typ+"-"+key))
			if flatPluginBinaryExists(path) {
				return nil, fmt.Errorf("plugin %q was not installed from the registry — remove %s yourself if you added it manually", key, path)
			}
		}
		return nil, fmt.Errorf("plugin %q is not installed", key)
	}

	binaryPath := filepath.Join(dir, pluginBinaryName(receipt.Binary))
	if err := removePluginBinary(binaryPath); err != nil {
		return nil, err
	}
	if err := deleteReceipt(dir, key); err != nil {
		return nil, err
	}
	return receipt, nil
}

// removePluginBinary deletes a plugin binary. On Windows a running plugin
// can't be deleted, so it is displaced the same way updates displace an
// in-use binary: renamed to a .old sidecar that discovery skips and a later
// install sweeps.
func removePluginBinary(path string) error {
	err := os.Remove(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if runtime.GOOS == "windows" {
		if derr := displaceWindowsBinary(path); derr == nil {
			return nil
		}
	}
	return fmt.Errorf("failed to remove plugin binary %s: %w", path, err)
}

// updateRegistryPlugins re-resolves every receipt against the registry and
// reinstalls any plugin whose manifest moved past the installed version.
// Pinned plugins are left alone. One plugin's failure doesn't stop the rest.
func (c *Config) updateRegistryPlugins(ctx context.Context) error {
	receipts, err := listReceipts(c.PluginDir())
	if err != nil {
		return err
	}

	var errs []error
	for _, receipt := range receipts {
		if receipt.Pinned {
			logging.Infof("registry plugin %q held at pinned version %s", receipt.Key, receipt.Version)
			continue
		}

		manifest, err := fetchManifest(ctx, c.registryURL(), receipt.Key)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to check registry plugin %q for updates: %w", receipt.Key, err))
			continue
		}
		if !registryVersionNewer(manifest.Version, receipt.Version) {
			continue
		}

		resolved, err := c.resolveFromManifest(ctx, manifest, "")
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to resolve registry plugin %q update: %w", receipt.Key, err))
			continue
		}
		if _, err := c.InstallResolved(ctx, resolved); err != nil {
			errs = append(errs, fmt.Errorf("failed to update registry plugin %q: %w", receipt.Key, err))
		}
	}
	return errors.Join(errs...)
}

// registryVersionNewer reports whether remote is newer than installed.
// Compared as semver when both parse; otherwise any difference counts as
// newer, since the registry manifest is the source of truth.
func registryVersionNewer(remote, installed string) bool {
	rv, rerr := semver.NewVersion(remote)
	iv, ierr := semver.NewVersion(installed)
	if rerr == nil && ierr == nil {
		return rv.GreaterThan(iv)
	}
	return remote != installed
}

// pluginTypeName maps the protobuf plugin type to the manifest/receipt
// string form.
func pluginTypeName(t pb.PluginType) string {
	switch t {
	case pb.PluginType_PARSER:
		return pluginTypeParser
	case pb.PluginType_PROVIDER:
		return pluginTypeProvider
	default:
		return ""
	}
}

// registryManagedModeErr returns an error when a plugin directory override is
// in effect: managed installs would write into a directory the user controls
// by hand, so registry operations are disabled, mirroring UpdatePlugins.
func (c *Config) registryManagedModeErr(action string) error {
	if c.Dir != "" {
		return fmt.Errorf("plugin %s are disabled while INFRACOST_CLI_PLUGIN_DIR is set (%s) — plugins are loaded from that directory; unset it to manage plugins automatically", action, c.Dir)
	}
	return nil
}
