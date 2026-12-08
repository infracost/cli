package scanner

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	pluginpb "github.com/infracost/proto/gen/go/infracost/plugin"
	"github.com/infracost/proto/gen/go/infracost/tree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// saveWithTreeDeps saves an entry for project the way ScanProject does.
func saveWithTreeDeps(t *testing.T, root, project string, paths ...string) {
	t.Helper()
	deps, ok := treeDependencies(root, project, paths, time.Now().Add(2*time.Hour))
	require.True(t, ok)
	resp := &pluginpb.ParseResponse{Tree: &tree.Tree{DependencyPaths: paths}}
	saveParsedResponse(testPlugin, testVersion, project, testFingerprint, deps, resp)
}

func load(project string) *pluginpb.ParseResponse {
	return loadParsedResponse(testPlugin, testVersion, project, testFingerprint)
}

func TestTreeDeps_UnchangedHits(t *testing.T) {
	setCacheRoot(t)
	root, project := setupRepo(t)
	saveWithTreeDeps(t, root, project, filepath.Join(root, "modules", "x", "main.tf"), "../../vars/prod.tfvars")

	assert.NotNil(t, load(project))
}

func TestTreeDeps_OutsideEditMisses(t *testing.T) {
	setCacheRoot(t)
	root, project := setupRepo(t)
	dep := filepath.Join(root, "modules", "x", "main.tf")
	saveWithTreeDeps(t, root, project, dep)

	writeFile(t, dep, `resource "aws_instance" "b" {}`)
	touch(t, dep)

	assert.Nil(t, load(project))
}

func TestTreeDeps_RelativeEditMisses(t *testing.T) {
	setCacheRoot(t)
	root, project := setupRepo(t)
	saveWithTreeDeps(t, root, project, "../../vars/prod.tfvars")

	touch(t, filepath.Join(root, "vars", "prod.tfvars"))

	assert.Nil(t, load(project))
}

func TestTreeDeps_MissingNotSaved(t *testing.T) {
	root, project := setupRepo(t)
	_, ok := treeDependencies(root, project, []string{filepath.Join(root, "vars", "gone.tfvars")}, time.Now().Add(time.Hour))
	assert.False(t, ok)
}

func TestTreeDeps_DeleteMisses(t *testing.T) {
	setCacheRoot(t)
	root, project := setupRepo(t)
	dep := filepath.Join(root, "vars", "prod.tfvars")
	saveWithTreeDeps(t, root, project, dep)

	require.NoError(t, os.Remove(dep))

	assert.Nil(t, load(project))
}

func TestTreeDeps_OutsideRootIgnored(t *testing.T) {
	setCacheRoot(t)
	root, project := setupRepo(t)
	outside := filepath.Join(t.TempDir(), "shared.tfvars")
	writeFile(t, outside, `a = 1`)
	saveWithTreeDeps(t, root, project, outside)

	touch(t, outside)

	assert.NotNil(t, load(project))
}

func TestTreeDeps_InsideProjectNotStored(t *testing.T) {
	root, project := setupRepo(t)
	deps, ok := treeDependencies(root, project, []string{"main.tf", filepath.Join(project, "main.tf")}, time.Now().Add(time.Hour))
	require.True(t, ok)
	assert.Empty(t, deps)
}

func TestTreeDeps_ChangedDuringParseNotSaved(t *testing.T) {
	root, project := setupRepo(t)
	dep := filepath.Join(root, "vars", "prod.tfvars")
	parseStart := time.Now()
	touch(t, dep)

	_, ok := treeDependencies(root, project, []string{dep}, parseStart)
	assert.False(t, ok)
}

func TestLoadParsedResponse_OldFormatMisses(t *testing.T) {
	setCacheRoot(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile()), 0o700))
	require.NoError(t, os.WriteFile(cacheFile(), []byte(testFingerprint), 0o600))

	assert.Nil(t, load(testProject))
}

func TestLoadParsedResponse_OversizedDepsLenMisses(t *testing.T) {
	setCacheRoot(t)
	entry, err := encodeCacheEntry(testFingerprint, nil, nil)
	require.NoError(t, err)
	binary.BigEndian.PutUint32(entry[len(cacheMagic)+fingerprintHexLen:], 0xFFFFFFFF)
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile()), 0o700))
	require.NoError(t, os.WriteFile(cacheFile(), entry, 0o600))

	assert.Nil(t, load(testProject))
}
