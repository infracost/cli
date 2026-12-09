package scanner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/infracost/cli/pkg/plugins"
	repoconfig "github.com/infracost/config"
	pluginpb "github.com/infracost/proto/gen/go/infracost/plugin"
	"github.com/infracost/proto/gen/go/infracost/tree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type countingParser struct {
	pluginpb.ParserServiceClient
	calls *int
}

func (p countingParser) Parse(context.Context, *pluginpb.ParseRequest, ...grpc.CallOption) (*pluginpb.ParseResponse, error) {
	*p.calls++
	return &pluginpb.ParseResponse{Tree: &tree.Tree{}}, nil
}

// scanTwice runs ScanProject twice on the same project and returns the
// number of parser calls.
func scanTwice(t *testing.T, root string, project *repoconfig.Project) int {
	t.Helper()
	calls := 0
	cfg := &plugins.Config{
		LoadParserPluginForProject: func(context.Context, string) (*plugins.ParserPlugin, error) {
			return &plugins.ParserPlugin{
				ParserServiceClient: countingParser{calls: &calls},
				Info:                &pluginpb.GetPluginInfoResponse{Name: "test-parser", Version: "0.0.0", Type: pluginpb.PluginType_PARSER},
				ParserConfig:        &pluginpb.GetParserConfigResponse{},
			}, nil
		},
		LoadProviderPlugins: func(context.Context) ([]*plugins.ProviderPlugin, error) { return nil, nil },
	}
	for range 2 {
		_, err := ScanProject(context.Background(), &ScanProjectOptions{RootDir: root, Project: project, Plugins: cfg})
		require.NoError(t, err)
	}
	return calls
}

func TestScanProject_BicepEntryFileSkipsParseCache(t *testing.T) {
	setCacheRoot(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "main.bicep"), "module st './modules/storage.bicep' = {\n  name: 'st'\n}\n")
	writeFile(t, filepath.Join(root, "modules", "storage.bicep"), "module sa 'br/public:avm/res/storage/storage-account:0.9.0' = {\n  name: 'sa'\n}\n")

	calls := scanTwice(t, root, &repoconfig.Project{Name: "bicep", Type: projectTypeBicep, Path: "main.bicep"})

	assert.Equal(t, 2, calls)
}

func TestScanProject_TerraformUsesParseCache(t *testing.T) {
	setCacheRoot(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "main.tf"), `resource "aws_instance" "a" {}`)

	calls := scanTwice(t, root, &repoconfig.Project{Name: "tf", Type: repoconfig.ProjectTypeTerraform, Path: "."})

	assert.Equal(t, 1, calls)
}
