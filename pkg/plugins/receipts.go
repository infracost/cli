package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/infracost/cli/internal/cache"
	"github.com/infracost/cli/pkg/logging"
)

// receiptsDirName is the subdirectory of the plugin directory where install
// receipts live. Discovery skips directories, so receipts are never dialed as
// plugin candidates, and cache pruning exempts the directory by name.
const receiptsDirName = cache.PluginReceiptsDirname

const receiptAPIVersion = "v1"

// Receipt records how a registry plugin was installed so uninstall, update,
// and list can manage it. A binary present in the plugin directory without a
// receipt is treated as manually installed: still loaded, never managed.
type Receipt struct {
	APIVersion string `json:"apiVersion"`
	// Key is the plugin's registry key (e.g. "crossplane").
	Key  string `json:"key"`
	Type string `json:"type"`
	// Binary is the installed binary's base name, without the .exe suffix.
	Binary  string `json:"binary"`
	Version string `json:"version"`
	// Pinned marks an install requested at an explicit version
	// (install key@version); update leaves pinned plugins alone.
	Pinned      bool      `json:"pinned"`
	Official    bool      `json:"official"`
	RegistryURL string    `json:"registryURL"`
	URI         string    `json:"uri"`
	SHA256      string    `json:"sha256"`
	InstalledAt time.Time `json:"installedAt"`
}

func receiptPath(pluginDir, key string) string {
	return filepath.Join(pluginDir, receiptsDirName, key+".json")
}

// readReceipt returns the receipt for key, or nil when none exists.
func readReceipt(pluginDir, key string) (*Receipt, error) {
	data, err := os.ReadFile(receiptPath(pluginDir, key)) //nolint:gosec // G304: path is derived from the plugin directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin receipt for %q: %w", key, err)
	}

	var r Receipt
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("failed to parse plugin receipt for %q: %w", key, err)
	}
	return &r, nil
}

// writeReceipt persists the receipt atomically: written to a temp file first
// so a crash can't leave a half-written receipt behind.
func writeReceipt(pluginDir string, r Receipt) error {
	r.APIVersion = receiptAPIVersion

	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode plugin receipt for %q: %w", r.Key, err)
	}

	path := receiptPath(pluginDir, r.Key)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("failed to create plugin receipts directory: %w", err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("failed to write plugin receipt for %q: %w", r.Key, err)
	}
	if err := renameWithRetry(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to write plugin receipt for %q: %w", r.Key, err)
	}
	return nil
}

// deleteReceipt removes the receipt for key; a missing receipt is not an error.
func deleteReceipt(pluginDir, key string) error {
	err := os.Remove(receiptPath(pluginDir, key))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove plugin receipt for %q: %w", key, err)
	}
	return nil
}

// listReceipts returns every readable receipt in the plugin directory, sorted
// by key. Corrupt receipts are skipped with a debug log rather than failing
// the whole listing.
func listReceipts(pluginDir string) ([]Receipt, error) {
	entries, err := os.ReadDir(filepath.Join(pluginDir, receiptsDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read plugin receipts directory: %w", err)
	}

	var receipts []Receipt
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		r, err := readReceipt(pluginDir, key)
		if err != nil {
			logging.Debugf("skipping unreadable plugin receipt %s: %v", entry.Name(), err)
			continue
		}
		if r != nil {
			receipts = append(receipts, *r)
		}
	}

	sort.Slice(receipts, func(i, j int) bool { return receipts[i].Key < receipts[j].Key })
	return receipts, nil
}
