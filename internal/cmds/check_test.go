package cmds

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/infracost/cli/internal/api/dashboard"
	dashboardmocks "github.com/infracost/cli/internal/api/dashboard/mocks"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/oauth2"
)

func TestCheckLevel(t *testing.T) {
	for _, tc := range []struct {
		comment, block bool
		want           string
	}{
		{true, true, checkLevelBlock},
		{true, false, checkLevelWarn},
		// Blocking without being in the PR comment doesn't block, as in the
		// PR check.
		{false, true, checkLevelWarn},
		{false, false, checkLevelWarn},
	} {
		assert.Equal(t, tc.want, checkLevel(tc.comment, tc.block), "comment=%v block=%v", tc.comment, tc.block)
	}
}

func TestToCheckResult(t *testing.T) {
	out := &format.Output{Projects: []format.ProjectOutput{{
		FinopsResults: []format.FinopsOutput{
			{
				PolicyID: "p-warn", PolicyName: "Graviton", PolicySlug: "aws-use-graviton", PolicyMessage: "Use Graviton.",
				IncludeInPullRequestComment: true,
				FailingResources: []format.FinopsFailingResourceOutput{{
					Name: "aws_instance.web", Line: 3,
					Issues: []format.FinopsIssueOutput{{Description: "Switch to m6g.large"}, {Description: "Or m7g.large"}},
				}},
			},
			{
				// Passed: no failing resources, so no issue.
				PolicyID: "p-pass", PolicyName: "gp3", IncludeInPullRequestComment: true, BlockPullRequest: true,
				FailingResources: []format.FinopsFailingResourceOutput{},
			},
			{
				PolicyID: "p-ai", PolicyName: "Deprecated models", PolicySlug: "ai-deprecated-models", PolicyMessage: "Flags deprecated models.",
				IncludeInPullRequestComment: true, BlockPullRequest: true,
				FailingResources: []format.FinopsFailingResourceOutput{{
					Name: `model_call["main.py"]["run"]["messages.create"][0]`, Path: "main.py", Line: 9,
					Issues: []format.FinopsIssueOutput{{Description: "`gpt-4o` is deprecated. Move to `gpt-6-luna`."}},
				}},
			},
		},
		TaggingResults: []format.TaggingOutput{{
			PolicyID: "t-1", PolicyName: "FinOps tags", Message: "Tag everything.",
			IncludeInPullRequestComment: true, BlockPullRequest: true,
			FailingResources: []format.FailingTaggingResourceOutput{{
				Address: "aws_instance.web", Line: 3, MissingMandatoryTags: []string{"Service"},
			}},
		}},
	}}}

	got := toCheckResult(out)

	// Blocking first, then by line; the passing policy has no issue.
	require.Len(t, got.Issues, 3)
	assert.Equal(t, CheckIssue{
		Kind: checkKindTagging, PolicyID: "t-1", PolicyName: "FinOps tags",
		Level: checkLevelBlock, Message: "Tag everything.", Description: "Missing mandatory tags: Service.",
		Address: "aws_instance.web", Line: 3,
	}, got.Issues[0])
	assert.Equal(t, CheckIssue{
		Kind: checkKindFinops, PolicyID: "p-ai", PolicyName: "Deprecated models", PolicySlug: "ai-deprecated-models",
		Level: checkLevelBlock, Message: "Flags deprecated models.", Description: "`gpt-4o` is deprecated. Move to `gpt-6-luna`.",
		Address: `model_call["main.py"]["run"]["messages.create"][0]`, Line: 9,
	}, got.Issues[1])
	assert.Equal(t, CheckIssue{
		Kind: checkKindFinops, PolicyID: "p-warn", PolicyName: "Graviton", PolicySlug: "aws-use-graviton",
		Level: checkLevelWarn, Message: "Use Graviton.", Description: "Switch to m6g.large\nOr m7g.large",
		Address: "aws_instance.web", Line: 3,
	}, got.Issues[2])
}

func TestToCheckResult_NoIssuesIsEmptyList(t *testing.T) {
	got := toCheckResult(&format.Output{Projects: []format.ProjectOutput{{}}})
	body, err := json.Marshal(got)
	require.NoError(t, err)
	// An empty list, not null, so an agent reads it as "no issues".
	assert.JSONEq(t, `{"issues":[]}`, string(body))
}

func TestDescribeTaggingFailure(t *testing.T) {
	schema := []format.TagSchemaEntry{
		{Key: "Environment", ValidValues: []string{"Dev", "Prod"}},
		{Key: "Team", ValidRegex: "^[a-z]+$"},
	}
	for name, tc := range map[string]struct {
		resource format.FailingTaggingResourceOutput
		want     string
	}{
		"missing mandatory tags": {
			format.FailingTaggingResourceOutput{MissingMandatoryTags: []string{"Service", "Owner"}},
			"Missing mandatory tags: Service, Owner.",
		},
		"invalid value with a suggestion": {
			format.FailingTaggingResourceOutput{InvalidTags: []format.InvalidTagOutput{{Key: "Environment", Value: "prod", Suggestion: "Prod"}}},
			`Tag "Environment" has an invalid value "prod". Use "Prod".`,
		},
		"empty value with allowed values": {
			format.FailingTaggingResourceOutput{InvalidTags: []format.InvalidTagOutput{{Key: "Environment"}}},
			`Tag "Environment" is empty. Use one of: Dev, Prod.`,
		},
		"invalid value with a regex": {
			format.FailingTaggingResourceOutput{InvalidTags: []format.InvalidTagOutput{{Key: "Team", Value: "Core"}}},
			`Tag "Team" has an invalid value "Core". Use a value matching ^[a-z]+$.`,
		},
		"invalid value of a tag the schema doesn't describe": {
			format.FailingTaggingResourceOutput{InvalidTags: []format.InvalidTagOutput{{Key: "Other", Value: "x"}}},
			`Tag "Other" has an invalid value "x".`,
		},
		"propagation problem": {
			format.FailingTaggingResourceOutput{PropagationProblems: []format.TagPropagationProblemOutput{{
				Attribute: "propagate_tags", ValidSources: []string{"SERVICE", "TASK_DEFINITION"}, AffectedTags: []string{"Service"},
			}}},
			"Tags Service aren't propagated: set propagate_tags to one of SERVICE, TASK_DEFINITION.",
		},
		"several problems, one per line": {
			format.FailingTaggingResourceOutput{
				MissingMandatoryTags: []string{"Service"},
				InvalidTags:          []format.InvalidTagOutput{{Key: "Environment"}},
			},
			"Missing mandatory tags: Service.\n" + `Tag "Environment" is empty. Use one of: Dev, Prod.`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, describeTaggingFailure(tc.resource, schema))
		})
	}
}

// checkConfig builds a config whose dashboard client returns runParameters.
// The org is pre-set so Check skips org resolution, as the cobra and MCP
// wrappers do it.
func checkConfig(t *testing.T, runParameters *dashboard.RunParameters) *config.Config {
	cfg := &config.Config{OrgID: "org-1"}
	m := dashboardmocks.NewMockClient(t)
	if runParameters != nil {
		m.EXPECT().RunParameters(mock.Anything, mock.Anything, mock.Anything).Return(*runParameters, nil).Once()
	}
	cfg.Dashboard.Client = func(*http.Client) dashboard.Client { return m }
	return cfg
}

func TestCheck_Errors(t *testing.T) {
	source := stubTokenSource{token: &oauth2.Token{AccessToken: "token"}}
	aiOff := &dashboard.RunParameters{FeatureFlags: json.RawMessage(`{"enableAiPlugin":false}`)}
	noFlags := &dashboard.RunParameters{}

	for name, tc := range map[string]struct {
		in            CheckInput
		runParameters *dashboard.RunParameters
		selfHosted    bool
		wantErr       string
	}{
		"empty snippet": {
			in:      CheckInput{Language: "python"},
			wantErr: "no snippet provided",
		},
		"unsupported language": {
			in:      CheckInput{Snippet: "puts 1", Language: "ruby"},
			wantErr: `unsupported language "ruby": use one of go, java, javascript, python, terraform, typescript`,
		},
		"self-hosted pricing": {
			in:         CheckInput{Snippet: "resource {}", Language: "terraform"},
			selfHosted: true,
			wantErr:    "check needs Infracost Cloud",
		},
		"code with the AI plugin off": {
			in:            CheckInput{Snippet: "import openai", Language: "python"},
			runParameters: aiOff,
			wantErr:       "AI policies aren't enabled for this organization, so there is nothing to check python code against",
		},
		"code with no feature flags": {
			// The language is matched case-insensitively.
			in:            CheckInput{Snippet: "import OpenAI from 'openai'", Language: "TypeScript"},
			runParameters: noFlags,
			wantErr:       "AI policies aren't enabled for this organization",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := checkConfig(t, tc.runParameters)
			if tc.selfHosted {
				cfg.PricingAPIKey = "key"
			}
			_, err := Check(context.Background(), cfg, source, tc.in, "test")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// TestCheckCmd_ValidatesBeforeLogin runs the command with no login: input
// and config errors must be reported before it tries to log in.
func TestCheckCmd_ValidatesBeforeLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		args       []string
		stdin      string
		selfHosted bool
		wantErr    string
	}{
		"self-hosted pricing": {
			args: []string{"--language", "terraform"}, stdin: "resource {}", selfHosted: true,
			wantErr: "check needs Infracost Cloud",
		},
		"unsupported language": {
			args: []string{"--language", "ruby"}, stdin: "puts 1",
			wantErr: `unsupported language "ruby"`,
		},
		"empty snippet": {
			args:    []string{"--language", "python"},
			wantErr: "no snippet provided",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A zero-value config has no auth set up: reaching login would
			// fail differently, or panic.
			cfg := &config.Config{}
			if tc.selfHosted {
				cfg.PricingAPIKey = "key"
			}
			cmd := CheckCmd(cfg)
			cmd.SetArgs(tc.args)
			cmd.SetIn(strings.NewReader(tc.stdin))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// TestCheckLanguages checks each code language's stub manifest is one its
// ecosystem can read, so the appcode parser claims the directory. Terraform
// has none: the snippet alone is the project.
func TestCheckLanguages(t *testing.T) {
	for name, lang := range checkLanguages {
		t.Run(name, func(t *testing.T) {
			require.NotEmpty(t, lang.file)
			if name == "terraform" {
				assert.False(t, lang.appCode())
				return
			}
			require.True(t, lang.appCode())
			content := []byte(lang.manifestContent)
			switch lang.manifest {
			case "requirements.txt":
				assert.Equal(t, "openai\n", lang.manifestContent)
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
				t.Fatalf("no check for manifest %q", lang.manifest)
			}
		})
	}
}

func TestRenderCheckHuman(t *testing.T) {
	t.Run("no issues", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, renderCheckHuman(&buf, CheckResult{Issues: []CheckIssue{}}))
		assert.Contains(t, buf.String(), "No policy issues found.")
	})

	t.Run("issues", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, renderCheckHuman(&buf, CheckResult{Issues: []CheckIssue{
			{PolicyName: "Deprecated models", Level: checkLevelBlock, Address: "model_call[0]", Line: 9, Description: "Move to `gpt-6-luna`."},
			{PolicyName: "Graviton", Level: checkLevelWarn, Address: "aws_instance.web", Message: "Use Graviton."},
		}}))
		out := buf.String()
		assert.Contains(t, out, "Deprecated models (blocking)")
		assert.Contains(t, out, "line 9: model_call[0]")
		assert.Contains(t, out, "Move to `gpt-6-luna`.")
		// A warning isn't labeled blocking, and falls back to the policy
		// message without a description.
		assert.NotContains(t, out, "Graviton (blocking)")
		assert.Contains(t, out, "Use Graviton.")
	})
}
