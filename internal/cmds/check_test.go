package cmds

import (
	"bytes"
	"context"
	"encoding/json"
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
					Name: "aws_instance.web", Path: "main.tf", Line: 3,
					Issues: []format.FinopsIssueOutput{{Description: "Switch to m6g.large"}, {Description: "Or m7g.large"}},
				}},
			},
			{
				// Passed: no failing resources, so no issue.
				PolicyID: "p-pass", PolicyName: "gp3", IncludeInPullRequestComment: true, BlockPullRequest: true,
				FailingResources: []format.FinopsFailingResourceOutput{},
			},
			{
				// In a module: its line is in the module's file, so the
				// module call's line is used.
				PolicyID: "p-nat", PolicyName: "NAT gateways", PolicySlug: "aws-nat-gateway", PolicyMessage: "Share NAT gateways.",
				IncludeInPullRequestComment: true, BlockPullRequest: true,
				FailingResources: []format.FinopsFailingResourceOutput{{
					Name: "module.vpc.aws_nat_gateway.this[0]", Path: "https://github.com/terraform-aws-modules/terraform-aws-vpc/blob/5.8.1/main.tf#L1123-L1140",
					Line: 1123, ModuleCallLine: 5,
					Issues: []format.FinopsIssueOutput{{Description: "Use a single NAT gateway."}},
				}},
			},
		},
		TaggingResults: []format.TaggingOutput{{
			PolicyID: "t-1", PolicyName: "FinOps tags", Message: "Tag everything.",
			IncludeInPullRequestComment: true, BlockPullRequest: true,
			FailingResources: []format.FailingTaggingResourceOutput{{
				Address: "aws_instance.web", Path: "main.tf", Line: 3, MissingMandatoryTags: []string{"Service"},
			}, {
				Address: "module.vpc.aws_vpc.this[0]", Path: "https://github.com/terraform-aws-modules/terraform-aws-vpc/blob/5.8.1/main.tf#L28-L40",
				Line: 28, ModuleCallLine: 5, MissingMandatoryTags: []string{"Service"},
			}},
		}},
	}}}

	got := toCheckResult(out, "main.tf")

	// Blocking first, then by line; the passing policy has no issue.
	require.Len(t, got.Issues, 4)
	assert.Equal(t, CheckIssue{
		Kind: checkKindTagging, PolicyID: "t-1", PolicyName: "FinOps tags",
		Level: checkLevelBlock, Message: "Tag everything.", Description: "Missing mandatory tags: Service.",
		Address: "aws_instance.web", Line: 3,
	}, got.Issues[0])
	assert.Equal(t, CheckIssue{
		Kind: checkKindFinops, PolicyID: "p-nat", PolicyName: "NAT gateways", PolicySlug: "aws-nat-gateway",
		Level: checkLevelBlock, Message: "Share NAT gateways.", Description: "Use a single NAT gateway.",
		Address: "module.vpc.aws_nat_gateway.this[0]", Line: 5,
	}, got.Issues[1])
	assert.Equal(t, CheckIssue{
		Kind: checkKindTagging, PolicyID: "t-1", PolicyName: "FinOps tags",
		Level: checkLevelBlock, Message: "Tag everything.", Description: "Missing mandatory tags: Service.",
		Address: "module.vpc.aws_vpc.this[0]", Line: 5,
	}, got.Issues[2])
	assert.Equal(t, CheckIssue{
		Kind: checkKindFinops, PolicyID: "p-warn", PolicyName: "Graviton", PolicySlug: "aws-use-graviton",
		Level: checkLevelWarn, Message: "Use Graviton.", Description: "Switch to m6g.large\nOr m7g.large",
		Address: "aws_instance.web", Line: 3,
	}, got.Issues[3])
}

func TestSnippetLine(t *testing.T) {
	assert.Equal(t, 9, snippetLine("app.py", "app.py", 9, 0), "defined in the snippet")
	assert.Equal(t, 5, snippetLine("main.tf", "https://github.com/org/mod/blob/v1/main.tf#L28-L40", 28, 5), "in a remote module")
	assert.Equal(t, 5, snippetLine("main.tf", ".infracost/terraform_modules/abc/main.tf", 28, 5), "in a downloaded module")
	assert.Equal(t, 4, snippetLine("template.yaml", "", 4, 0), "no path, not in a module")
	assert.Equal(t, 4, snippetLine("template.yaml", "./template.yaml", 4, 0), "path spelt differently, not in a module")
}

func TestToCheckResult_NoIssuesIsEmptyList(t *testing.T) {
	got := toCheckResult(&format.Output{Projects: []format.ProjectOutput{{}}}, "main.tf")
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
			in:      CheckInput{Filename: "app.py"},
			wantErr: "no snippet provided",
		},
		"no filename": {
			in:      CheckInput{Snippet: "resource {}"},
			wantErr: "no filename provided: give the name the file would have in the repository, such as main.tf",
		},
		"filename with a directory": {
			in:      CheckInput{Snippet: "resource {}", Filename: "../main.tf"},
			wantErr: `invalid filename "../main.tf"`,
		},
		"self-hosted pricing": {
			in:         CheckInput{Snippet: "resource {}", Filename: "main.tf"},
			selfHosted: true,
			wantErr:    "check needs Infracost Cloud",
		},
		"code with the AI plugin off": {
			in:            CheckInput{Snippet: "import openai", Filename: "app.py"},
			runParameters: aiOff,
			wantErr:       "app.py is application code, which is only scanned for organizations with AI policies, and this organization doesn't have them",
		},
		"code with no feature flags": {
			// The extension is matched case-insensitively.
			in:            CheckInput{Snippet: "import OpenAI from 'openai'", Filename: "Index.TS"},
			runParameters: noFlags,
			wantErr:       "Index.TS is application code",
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
			args: []string{"--filename", "main.tf"}, stdin: "resource {}", selfHosted: true,
			wantErr: "check needs Infracost Cloud",
		},
		"filename with a directory": {
			args: []string{"--filename", "infra/main.tf"}, stdin: "resource {}",
			wantErr: `invalid filename "infra/main.tf"`,
		},
		"empty snippet": {
			args:    []string{"--filename", "app.py"},
			wantErr: "no snippet provided",
		},
		"no filename flag": {
			stdin:   "resource {}",
			wantErr: `required flag(s) "filename" not set`,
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

func TestCheckOutcome(t *testing.T) {
	critical := format.DiagnosticOutput{Severity: "critical", Prefix: "Failed to load module", Message: `module source "./modules/vpc" does not exist`}
	warning := format.DiagnosticOutput{Severity: "warning", Prefix: "Missing input variable", Message: "missing input variable"}
	resource := format.ResourceOutput{Name: "aws_instance.web"}
	failing := []format.FinopsOutput{{
		PolicyID: "p-1", PolicyName: "Graviton", IncludeInPullRequestComment: true, BlockPullRequest: true,
		FailingResources: []format.FinopsFailingResourceOutput{{Name: "aws_instance.web", Line: 9}},
	}}

	for name, tc := range map[string]struct {
		filename     string
		project      format.ProjectOutput
		wantErr      string
		wantIssues   int
		wantWarnings []string
	}{
		"nothing parsed, critical diagnostics": {
			filename: "main.tf",
			project:  format.ProjectOutput{Diagnostics: []format.DiagnosticOutput{critical, warning}},
			wantErr:  `the snippet couldn't be checked: Failed to load module: module source "./modules/vpc" does not exist`,
		},
		"partly parsed: issues plus the critical diagnostics as warnings": {
			filename:     "main.tf",
			project:      format.ProjectOutput{Resources: []format.ResourceOutput{resource}, FinopsResults: failing, Diagnostics: []format.DiagnosticOutput{critical, warning}},
			wantIssues:   1,
			wantWarnings: []string{`Failed to load module: module source "./modules/vpc" does not exist`},
		},
		"parsed with only warnings": {
			filename:   "main.tf",
			project:    format.ProjectOutput{Resources: []format.ResourceOutput{resource}, FinopsResults: failing, Diagnostics: []format.DiagnosticOutput{warning}},
			wantIssues: 1,
		},
		"IaC with no resources": {
			// e.g. a snippet of variables: an empty result would read as
			// "checked and fine".
			filename: "main.tf",
			project:  format.ProjectOutput{},
			wantErr:  "no resources found in main.tf, so there was nothing to check",
		},
		"IaC with no resources and only warnings": {
			filename: "main.tf",
			project:  format.ProjectOutput{Diagnostics: []format.DiagnosticOutput{warning}},
			wantErr:  "no resources found in main.tf, so there was nothing to check",
		},
		"issues with no resources are still returned": {
			filename:   "app.py",
			project:    format.ProjectOutput{FinopsResults: failing},
			wantIssues: 1,
		},
		"application code with nothing found": {
			filename: "test_app.py",
			project:  format.ProjectOutput{},
			wantErr:  "no LLM client or call found in test_app.py, so there was nothing to check",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := checkOutcome(&format.Output{Projects: []format.ProjectOutput{tc.project}}, tc.filename)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got.Issues, tc.wantIssues)
			if tc.wantWarnings == nil {
				assert.Empty(t, got.Warnings)
			} else {
				assert.Equal(t, tc.wantWarnings, got.Warnings)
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

	t.Run("warnings", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, renderCheckHuman(&buf, CheckResult{Issues: []CheckIssue{}, Warnings: []string{"Failed to load module: missing"}}))
		out := buf.String()
		assert.Contains(t, out, "Only part of the snippet was checked:")
		assert.Contains(t, out, "Failed to load module: missing")
		assert.Contains(t, out, "No policy issues found.")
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
