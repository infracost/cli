package scanner

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/infracost/cli/internal/cache"
	"github.com/infracost/cli/pkg/logging"
	"github.com/infracost/go-proto/pkg/diagnostic"
	parserpb "github.com/infracost/proto/gen/go/infracost/parser"
	"github.com/infracost/proto/gen/go/infracost/parser/options"
	pluginpb "github.com/infracost/proto/gen/go/infracost/plugin"
	"google.golang.org/protobuf/proto"
)

// fingerprintHexLen is the byte length of the hex-encoded SHA256
// fingerprint stored at the head of every parser-results cache file.
const fingerprintHexLen = 64

// fingerprintProject produces a hex SHA256 of every file's
// (path, mtime-ns, size) under projectDir and each of depPaths. depPaths
// are relative to rootDir and may be files, dirs or globs; a missing one
// hashes a marker so it appearing later is a cache miss. Hashed paths are
// relative to rootDir. Skip dirs come from [cache.SkipDirs] so the
// parser-result cache and the source-freshness check stay in lockstep.
// extra is mixed in first so parser input changes (RawOptions) also
// change the fingerprint.
//
// mtime-based fingerprinting is deliberately content-blind: a re-save
// with identical content invalidates the cache, and an upstream module
// bump (within a >= constraint) that doesn't touch local files
// doesn't. The escape hatch is `infracost cache clear`.
func fingerprintProject(rootDir, projectDir string, depPaths []string, extra []byte) (string, error) {
	h := sha256.New()
	if len(extra) > 0 {
		h.Write(extra)
		h.Write([]byte{0})
	}

	projectRel, err := filepath.Rel(rootDir, projectDir)
	if err != nil {
		return "", err
	}
	if _, err := hashTree(h, projectDir, projectRel); err != nil {
		return "", err
	}

	for _, dep := range resolveDependencyPaths(rootDir, projectDir, depPaths) {
		if dep.target == "" {
			h.Write([]byte("missing:" + dep.rel))
			h.Write([]byte{0})
			continue
		}
		if _, err := hashTree(h, dep.target, dep.rel); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// dependencyPath is a dep keyed by its rootDir-relative path. target is
// the symlink-resolved path to walk, or "" when the dep is missing.
type dependencyPath struct {
	rel    string
	target string
}

// resolveDependencyPaths expands depPaths into sorted, de-duplicated
// rootDir-relative paths, dropping any inside projectDir. Symlinks are
// resolved; a dangling one is missing.
func resolveDependencyPaths(rootDir, projectDir string, depPaths []string) []dependencyPath {
	seen := make(map[string]bool)
	var out []dependencyPath
	add := func(abs string) {
		abs = filepath.Clean(abs)
		if isWithin(projectDir, abs) {
			return
		}
		rel, err := filepath.Rel(rootDir, abs)
		if err != nil {
			rel = abs
		}
		if seen[rel] {
			return
		}
		seen[rel] = true
		target, err := filepath.EvalSymlinks(abs)
		if err != nil {
			target = ""
		}
		out = append(out, dependencyPath{rel: rel, target: target})
	}

	for _, dep := range depPaths {
		abs := filepath.Join(rootDir, dep)
		if _, err := os.Lstat(abs); err == nil {
			add(abs)
			continue
		}
		matches, err := filepath.Glob(abs)
		if err != nil || len(matches) == 0 {
			add(abs)
			continue
		}
		for _, m := range matches {
			add(m)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

func isWithin(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// hashTree hashes every file under root (or root itself, if a file),
// naming each by label joined with its path relative to root. It returns
// the newest file mtime it saw.
func hashTree(h hash.Hash, root, label string) (int64, error) {
	var sizeBuf, nsBuf [8]byte
	var newest int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != root && cache.SkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		newest = max(newest, info.ModTime().UnixNano())
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		h.Write([]byte(filepath.Join(label, rel)))
		h.Write([]byte{0})
		binary.BigEndian.PutUint64(nsBuf[:], uint64(info.ModTime().UnixNano())) //nolint:gosec // G115: bit-pattern cast for hashing, sign irrelevant
		h.Write(nsBuf[:])
		binary.BigEndian.PutUint64(sizeBuf[:], uint64(info.Size())) //nolint:gosec // G115: file sizes are non-negative
		h.Write(sizeBuf[:])
		return nil
	})
	return newest, err
}

// genericOptionsFingerprint returns the parts of GenericOptions that can
// change a parse, deterministically marshaled. Per-run and auth fields
// are cleared.
func genericOptionsFingerprint(g *options.GenericOptions) ([]byte, error) {
	if g == nil {
		return nil, nil
	}
	c := proto.Clone(g).(*options.GenericOptions) //nolint:errcheck,forcetypeassert // Clone returns the input's type
	c.TemporaryDirectory = ""
	c.FetchAuth = nil
	c.CredentialSets = nil
	c.AwsCredentials = nil
	return proto.MarshalOptions{Deterministic: true}.Marshal(c)
}

// parserCacheDir returns the subdirectory of parser-results that holds
// entries for one (plugin name, plugin version) pair. Sanitizes the
// plugin name by swapping `/` for `_` so plugin names that look like
// repo paths (e.g. `infracost/terraform`) don't escape the cache root.
// Version-keying means an upgraded plugin automatically misses the old
// cache; the 24h prune cleans the old version dir up.
func parserCacheDir(pluginName, pluginVersion string) string {
	safeName := strings.ReplaceAll(pluginName, "/", "_")
	if safeName == "" {
		safeName = "_unknown"
	}
	safeVersion := pluginVersion
	if safeVersion == "" {
		safeVersion = "_unknown"
	}
	return filepath.Join(cache.ParserResultsDir(), safeName, safeVersion)
}

// projectCacheFilename hashes the absolute project path into a stable
// filename (one file per project within a plugin/version dir). The
// fingerprint validates freshness inside that file.
func projectCacheFilename(absProjectPath string) string {
	h := sha256.Sum256([]byte(absProjectPath))
	return hex.EncodeToString(h[:]) + ".pb"
}

// isCacheable reports whether resp holds no transient diagnostic. Each
// diagnostic is checked alone, because [diagnostic.Diagnostics.Add] keeps only the first 10 non-critical ones.
func isCacheable(resp *pluginpb.ParseResponse) bool {
	for _, d := range resp.GetDiagnostics() {
		if diagnostic.FromProto([]*parserpb.Diagnostic{d}).Transient().Len() > 0 {
			return false
		}
	}
	return true
}

// bicepRegistryRef matches a Bicep registry or template spec reference,
// direct (br:, ts:) or by a bicepconfig.json alias (br/, ts/).
var bicepRegistryRef = regexp.MustCompile(`'(?:br|ts)[:/]`)

// usesBicepRegistryModule reports whether any .bicep or .bicepparam file
// under projectDir references a registry module. A registry tag can move
// with no repo change, so such a parse is never cached.
func usesBicepRegistryModule(projectDir string) bool {
	found := false
	_ = filepath.WalkDir(projectDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != projectDir && cache.SkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".bicep" && ext != ".bicepparam" {
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // G304: walking the user's own project
		if err == nil && bicepRegistryRef.Match(data) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// cacheMagic heads every parser-results cache file. Bump the version byte
// when the layout changes: older entries then read as a miss.
const cacheMagic = "ICPC\x02"

// maxDepsLen caps the deps list in a cache file, so a damaged length
// can't trigger a huge allocation.
const maxDepsLen = 16 << 20

// mtimeSlack covers filesystems with coarse mtimes (FAT is 2s).
const mtimeSlack = 2 * time.Second

// fileStat is a dependency's freshness record. A missing path has a zero
// ModTime. For a directory, ModTime is the newest mtime in it and Digest
// hashes every file's (path, mtime, size).
type fileStat struct {
	Path    string `json:"p"`
	ModTime int64  `json:"m,omitempty"`
	Size    int64  `json:"s,omitempty"`
	Digest  string `json:"d,omitempty"`
}

func statFile(path string) fileStat {
	info, err := os.Stat(path)
	if err != nil {
		return fileStat{Path: path}
	}
	if !info.IsDir() {
		return fileStat{Path: path, ModTime: info.ModTime().UnixNano(), Size: info.Size()}
	}
	h := sha256.New()
	newest, err := hashTree(h, path, "")
	if err != nil {
		return fileStat{Path: path}
	}
	return fileStat{Path: path, ModTime: max(newest, info.ModTime().UnixNano()), Digest: hex.EncodeToString(h.Sum(nil))}
}

// inSkippedDir reports whether path is under a [cache.SkipDirs] dir below
// projectDir. The project walk skips those, so they need their own check.
func inSkippedDir(projectDir, path string) bool {
	rel, err := filepath.Rel(projectDir, path)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if cache.SkipDirs[part] {
			return true
		}
	}
	return false
}

// treeDependencies stats each of the tree's dependency paths that is
// inside rootDir. Paths the project walk covers are skipped. Paths outside
// rootDir are skipped too (module caches, temp dirs). A relative path is
// joined to projectDir. ok is false if a dependency is missing or its
// mtime falls in the parse window, as the parse may have read other
// content.
func treeDependencies(rootDir, projectDir string, paths []string, parseStart, parseEnd time.Time) (deps []fileStat, ok bool) {
	from := parseStart.Add(-mtimeSlack).UnixNano()
	to := parseEnd.UnixNano()
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(projectDir, p)
		}
		p = filepath.Clean(p)
		if !isWithin(rootDir, p) || (isWithin(projectDir, p) && !inSkippedDir(projectDir, p)) {
			continue
		}
		st := statFile(p)
		if st.ModTime == 0 || (st.ModTime >= from && st.ModTime <= to) {
			return nil, false
		}
		deps = append(deps, st)
	}
	return deps, true
}

// changedDependency returns the first dep whose stat differs from now, or "".
func changedDependency(deps []fileStat) string {
	for _, d := range deps {
		if statFile(d.Path) != d {
			return d.Path
		}
	}
	return ""
}

// encodeCacheEntry lays out a cache file: magic, fingerprint, uint32
// length of the JSON deps list, the deps list, then the response.
func encodeCacheEntry(fingerprint string, deps []fileStat, data []byte) ([]byte, error) {
	depsJSON, err := json.Marshal(deps)
	if err != nil {
		return nil, err
	}
	if len(depsJSON) > maxDepsLen {
		return nil, fmt.Errorf("deps list is %d bytes, over the %d byte cap", len(depsJSON), maxDepsLen)
	}
	out := make([]byte, 0, len(cacheMagic)+fingerprintHexLen+4+len(depsJSON)+len(data))
	out = append(out, cacheMagic...)
	out = append(out, fingerprint...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(depsJSON))) //nolint:gosec // G115: capped by maxDepsLen
	out = append(out, depsJSON...)
	return append(out, data...), nil
}

// decodeCacheEntry reads the header written by encodeCacheEntry. ok is
// false for an old or corrupt file.
func decodeCacheEntry(r io.Reader) (fingerprint string, deps []fileStat, ok bool) {
	header := make([]byte, len(cacheMagic)+fingerprintHexLen+4)
	if _, err := io.ReadFull(r, header); err != nil {
		return "", nil, false
	}
	if string(header[:len(cacheMagic)]) != cacheMagic {
		return "", nil, false
	}
	fingerprint = string(header[len(cacheMagic) : len(cacheMagic)+fingerprintHexLen])
	depsLen := binary.BigEndian.Uint32(header[len(cacheMagic)+fingerprintHexLen:])
	if depsLen > maxDepsLen {
		return "", nil, false
	}
	depsJSON := make([]byte, depsLen)
	if _, err := io.ReadFull(r, depsJSON); err != nil {
		return "", nil, false
	}
	if err := json.Unmarshal(depsJSON, &deps); err != nil {
		return "", nil, false
	}
	return fingerprint, deps, true
}

// loadParsedResponse returns a previously-cached Parse response for
// absProjectPath whose stored fingerprint matches the supplied one and
// whose stored dependencies are unchanged. Returns nil for any failure
// (cache miss, fingerprint mismatch, changed dependency, old format,
// unreadable / corrupt file, not cacheable) — the caller falls back to
// re-parsing.
func loadParsedResponse(pluginName, pluginVersion, absProjectPath, fingerprint string) *pluginpb.ParseResponse {
	path := filepath.Join(parserCacheDir(pluginName, pluginVersion), projectCacheFilename(absProjectPath))
	f, err := os.Open(path) //nolint:gosec // G304: path is derived from the cache root, not user input
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logging.Debugf("parser cache open failed for %q: %s", path, err)
		}
		return nil
	}
	defer func() { _ = f.Close() }()

	stored, deps, ok := decodeCacheEntry(f)
	if !ok {
		logging.Debugf("parser cache entry %q is old or corrupt, removing", path)
		_ = f.Close() // Windows can't remove an open file
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			logging.Debugf("failed to remove parser cache entry %q: %s", path, err)
		}
		return nil
	}
	if stored != fingerprint {
		return nil
	}
	if changed := changedDependency(deps); changed != "" {
		logging.Debugf("parser cache miss for %q: dependency %q changed", absProjectPath, changed)
		return nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	var resp pluginpb.ParseResponse
	if err := proto.Unmarshal(data, &resp); err != nil {
		logging.Debugf("parser cache unmarshal failed for %q: %s", path, err)
		return nil
	}
	if !isCacheable(&resp) {
		logging.Debugf("parser cache entry %q holds transient diagnostics, removing", path)
		_ = f.Close() // Windows can't remove an open file
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			logging.Debugf("failed to remove parser cache entry %q: %s", path, err)
		}
		return nil
	}
	return &resp
}

// saveParsedResponse writes the Parse response for absProjectPath into
// the parser-results cache, with the fingerprint and dependency stats
// loadParsedResponse checks. Uses os.CreateTemp so concurrent saves
// don't clobber a shared `.tmp` file. Best-effort — write failures are
// logged and swallowed so a flaky cache write never aborts a scan.
// Responses with transient diagnostics are not saved.
func saveParsedResponse(pluginName, pluginVersion, absProjectPath, fingerprint string, deps []fileStat, resp *pluginpb.ParseResponse) {
	if !isCacheable(resp) {
		logging.Debugf("not caching parser response for %q: transient diagnostics", absProjectPath)
		return
	}
	dir := parserCacheDir(pluginName, pluginVersion)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logging.Warnf("failed to create parser results cache dir %q: %s", dir, err)
		return
	}

	data, err := proto.Marshal(resp)
	if err != nil {
		logging.Warnf("failed to marshal parser response for cache: %s", err)
		return
	}
	out, err := encodeCacheEntry(fingerprint, deps, data)
	if err != nil {
		logging.Warnf("failed to encode parser cache entry: %s", err)
		return
	}

	tmp, err := os.CreateTemp(dir, "parser-*.tmp")
	if err != nil {
		logging.Warnf("failed to create parser cache tmp file in %q: %s", dir, err)
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		logging.Warnf("failed to write parser cache %q: %s", tmpPath, err)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		logging.Warnf("failed to close parser cache %q: %s", tmpPath, err)
		return
	}

	finalPath := filepath.Join(dir, projectCacheFilename(absProjectPath))
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		logging.Warnf("failed to commit parser cache %q: %s", finalPath, err)
	}
}
