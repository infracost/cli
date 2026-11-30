package cmds

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/infracost/cli/internal/cache"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/oauth2"
)

func TestValidateSnippetFilename(t *testing.T) {
	for _, name := range []string{"main.tf", "terragrunt.hcl", "template.yaml", "azuredeploy.json", "app.py", "Main.java", ".env"} {
		assert.NoError(t, validateSnippetFilename(name), name)
	}
	for _, name := range []string{"", ".", "..", "../main.tf", "infra/main.tf", `infra\main.tf`, "/etc/passwd"} {
		err := validateSnippetFilename(name)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "give a file name without a directory")
	}
}

func TestSnippetFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		filename string
		want     []string
	}{
		"terraform":               {"main.tf", []string{"main.tf"}},
		"cloudformation":          {"template.yaml", []string{"template.yaml"}},
		"python":                  {"app.py", []string{"app.py", "requirements.txt"}},
		"typescript":              {"index.ts", []string{"index.ts", "package.json"}},
		"jsx":                     {"App.jsx", []string{"App.jsx", "package.json"}},
		"go":                      {"main.go", []string{"go.mod", "main.go"}},
		"java":                    {"Main.java", []string{"Main.java", "pom.xml"}},
		"extension in any case":   {"APP.PY", []string{"APP.PY", "requirements.txt"}},
		"a manifest isn't code":   {"go.mod", []string{"go.mod"}},
		"package.json isn't code": {"package.json", []string{"package.json"}},
	} {
		t.Run(name, func(t *testing.T) {
			files := snippetFiles(tc.filename, "content")
			var names []string
			for n := range files {
				names = append(names, n)
			}
			assert.ElementsMatch(t, tc.want, names)
			assert.Equal(t, "content", files[tc.filename], "the snippet is written as given")
			assert.Equal(t, len(tc.want) > 1, isAppCode(tc.filename))
		})
	}
}

// TestAppCodeManifests checks each stub manifest is one its ecosystem can
// read and lists an AI SDK, so the appcode parser claims the directory.
func TestAppCodeManifests(t *testing.T) {
	seen := map[string]bool{}
	for ext, m := range appCodeManifests {
		if seen[m.name] {
			continue
		}
		seen[m.name] = true
		t.Run(m.name, func(t *testing.T) {
			content := []byte(m.content)
			switch m.name {
			case "requirements.txt":
				assert.Equal(t, "openai\n", m.content)
			case "package.json":
				var pkg struct {
					Dependencies map[string]string `json:"dependencies"`
				}
				require.NoError(t, json.Unmarshal(content, &pkg))
				assert.Contains(t, pkg.Dependencies, "openai")
			case "go.mod":
				f, err := modfile.Parse("go.mod", content, nil)
				require.NoError(t, err)
				require.Len(t, f.Require, 1)
				assert.Equal(t, "github.com/openai/openai-go", f.Require[0].Mod.Path)
				assert.False(t, f.Require[0].Indirect)
			case "pom.xml":
				var pom struct {
					Dependencies []struct {
						GroupID    string `xml:"groupId"`
						ArtifactID string `xml:"artifactId"`
					} `xml:"dependencies>dependency"`
				}
				require.NoError(t, xml.Unmarshal(content, &pom))
				require.Len(t, pom.Dependencies, 1)
				assert.Equal(t, "com.openai", pom.Dependencies[0].GroupID)
				assert.Equal(t, "openai-java", pom.Dependencies[0].ArtifactID)
			default:
				t.Fatalf("no check for manifest %q (extension %s)", m.name, ext)
			}
		})
	}
}

func TestPrice_InvalidFilename(t *testing.T) {
	source := stubTokenSource{token: &oauth2.Token{AccessToken: "token"}}
	cfg := checkConfig(t, nil)
	_, err := Price(context.Background(), cfg, source, &cache.MemoryStore{}, PriceInput{IaC: "resource {}", Filename: "../main.tf"}, "test")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid filename "../main.tf"`)
}

// With self-hosted pricing there is no organization, and application code
// isn't scanned, so price says that rather than blaming the organization.
func TestPrice_SelfHostedCode(t *testing.T) {
	cfg := &config.Config{PricingAPIKey: "key", PricingEndpoint: "https://pricing.example.com"}
	_, err := Price(context.Background(), cfg, nil, &cache.MemoryStore{}, PriceInput{IaC: "import openai", Filename: "app.py"}, "test")
	require.Error(t, err)
	assert.Equal(t, "app.py is application code, which isn't scanned with self-hosted pricing (INFRACOST_CLI_PRICING_API_KEY is set)", err.Error())
}

// TestPriceCmd_ValidatesFilenameBeforeLogin runs the command with no login:
// a bad --filename must be reported before it tries to log in.
func TestPriceCmd_ValidatesFilenameBeforeLogin(t *testing.T) {
	cmd := PriceCmd(&config.Config{})
	cmd.SetArgs([]string{"--filename", "infra/main.tf"})
	cmd.SetIn(strings.NewReader("resource {}"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid filename "infra/main.tf"`)
}

func TestTrimSnippetDir(t *testing.T) {
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	o := &format.Output{Projects: []format.ProjectOutput{{Diagnostics: []format.DiagnosticOutput{
		{Message: "failed to parse tf file: " + filepath.Join(dir, "main.tf") + ":1,1-25: Argument required", Location: filepath.Join(dir, "main.tf") + ":1"},
		{Message: "no files found in directory: " + dir},
		{Message: "failed to parse " + filepath.Join(resolved, "app.py")},
		{Message: "unrelated /var/other/path stays"},
	}}}}
	trimSnippetDir(o, dir)

	d := o.Projects[0].Diagnostics
	assert.Equal(t, "failed to parse tf file: main.tf:1,1-25: Argument required", d[0].Message)
	assert.Equal(t, "main.tf:1", d[0].Location)
	assert.Equal(t, "no files found in directory: .", d[1].Message)
	assert.Equal(t, "failed to parse app.py", d[2].Message)
	assert.Equal(t, "unrelated /var/other/path stays", d[3].Message)
}
