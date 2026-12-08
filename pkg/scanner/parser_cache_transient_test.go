package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infracost/go-proto/pkg/diagnostic"
	parserpb "github.com/infracost/proto/gen/go/infracost/parser"
	pluginpb "github.com/infracost/proto/gen/go/infracost/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	testPlugin  = "infracost/terraform"
	testVersion = "v1.0.0"
	testProject = "/repo/envs/prod"
)

var testFingerprint = strings.Repeat("a", fingerprintHexLen)

func setCacheRoot(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("HOME", dir)
}

func cacheFile() string {
	return filepath.Join(parserCacheDir(testPlugin, testVersion), projectCacheFilename(testProject))
}

func diag(t parserpb.DiagnosticType, msg string) *parserpb.Diagnostic {
	return diagnostic.New(t, "%s", msg).ToProto()
}

func TestSaveParsedResponse_SkipsModuleFetchError(t *testing.T) {
	setCacheRoot(t)
	resp := &pluginpb.ParseResponse{Diagnostics: []*parserpb.Diagnostic{
		diag(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_MODULE_FETCH_ERROR, "timeout"),
	}}

	saveParsedResponse(testPlugin, testVersion, testProject, testFingerprint, nil, resp)

	assert.NoFileExists(t, cacheFile())
}

func TestSaveParsedResponse_SkipsLateTransientWarning(t *testing.T) {
	setCacheRoot(t)
	var diags []*parserpb.Diagnostic
	for range 10 {
		diags = append(diags, diag(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_MISSING_INPUT_VARIABLE, "var"))
	}
	diags = append(diags, diag(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_REMOTE_VARIABLE_LOAD_ERROR, "remote"))

	saveParsedResponse(testPlugin, testVersion, testProject, testFingerprint, nil, &pluginpb.ParseResponse{Diagnostics: diags})

	assert.NoFileExists(t, cacheFile())
}

func TestParsedResponse_CleanRoundTrip(t *testing.T) {
	setCacheRoot(t)
	resp := &pluginpb.ParseResponse{}

	saveParsedResponse(testPlugin, testVersion, testProject, testFingerprint, nil, resp)

	got := loadParsedResponse(testPlugin, testVersion, testProject, testFingerprint)
	require.NotNil(t, got)
	assert.True(t, proto.Equal(resp, got))
}

func TestParsedResponse_StableCriticalRoundTrip(t *testing.T) {
	setCacheRoot(t)
	resp := &pluginpb.ParseResponse{Diagnostics: []*parserpb.Diagnostic{
		diag(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_HCL_PARSE_ERROR, "bad hcl"),
	}}
	require.True(t, resp.Diagnostics[0].Critical)

	saveParsedResponse(testPlugin, testVersion, testProject, testFingerprint, nil, resp)

	got := loadParsedResponse(testPlugin, testVersion, testProject, testFingerprint)
	require.NotNil(t, got)
	assert.True(t, proto.Equal(resp, got))
}

func TestLoadParsedResponse_RejectsTransientOnDisk(t *testing.T) {
	setCacheRoot(t)
	resp := &pluginpb.ParseResponse{Diagnostics: []*parserpb.Diagnostic{
		diag(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_MODULE_FETCH_ERROR, "timeout"),
	}}
	data, err := proto.Marshal(resp)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(cacheFile()), 0o700))
	entry, err := encodeCacheEntry(testFingerprint, nil, data)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cacheFile(), entry, 0o600))

	assert.Nil(t, loadParsedResponse(testPlugin, testVersion, testProject, testFingerprint))
	assert.NoFileExists(t, cacheFile())
}
