package cmds

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/infracost/cli/internal/api/dashboard"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/infracost/cli/internal/ui"
	pkgscanner "github.com/infracost/cli/pkg/scanner"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// CheckInput is the parsed input for `check`. CheckCmd reads the snippet from
// stdin and the language from --language; the MCP `check` tool populates both
// from the request payload.
type CheckInput struct {
	Snippet  string `json:"snippet" jsonschema:"The source to check: Terraform, or application code such as an LLM call you are about to write. Required."`
	Language string `json:"language" jsonschema:"The snippet's language: terraform, python, javascript, typescript, go or java. Required."`
}

// Issue kinds, for CheckIssue.Kind.
const (
	checkKindFinops  = "finops"
	checkKindTagging = "tagging"
)

// Issue levels, for CheckIssue.Level, as the PR check would show the issue.
const (
	checkLevelBlock = "block"
	checkLevelWarn  = "warn"
)

// CheckIssue is one failing policy on one resource of the snippet.
type CheckIssue struct {
	Kind        string `json:"kind" jsonschema:"finops (which includes AI and cloud security policies) or tagging."`
	PolicyID    string `json:"policy_id"`
	PolicyName  string `json:"policy_name"`
	PolicySlug  string `json:"policy_slug,omitempty"`
	Level       string `json:"level" jsonschema:"block: this issue would block the pull request check. warn: it would be reported without blocking."`
	Message     string `json:"message,omitempty" jsonschema:"The policy's message."`
	Description string `json:"description,omitempty" jsonschema:"What is wrong with this resource and, where known, how to fix it."`
	Address     string `json:"address" jsonschema:"The failing resource, or for application code the failing model call."`
	Line        int    `json:"line,omitempty" jsonschema:"The line in the snippet where the failing resource or call starts."`
}

// CheckResult is the typed output of `check`: blocking issues first, then by
// line.
type CheckResult struct {
	Issues []CheckIssue `json:"issues"`
}

// checkLanguage is how a snippet of one language is written for its parser.
type checkLanguage struct {
	// file is the name the snippet is written as.
	file string
	// manifest, when set, is written next to the snippet so the appcode
	// parser claims the directory. It needs to list an AI SDK; which one
	// doesn't change what is found, since calls are detected from the
	// snippet's own imports.
	manifest, manifestContent string
}

func (l checkLanguage) appCode() bool { return l.manifest != "" }

var checkLanguages = map[string]checkLanguage{
	"terraform":  {file: "main.tf"},
	"python":     {file: "main.py", manifest: "requirements.txt", manifestContent: "openai\n"},
	"javascript": {file: "index.js", manifest: "package.json", manifestContent: `{"dependencies":{"openai":"*"}}` + "\n"},
	"typescript": {file: "index.ts", manifest: "package.json", manifestContent: `{"dependencies":{"openai":"*"}}` + "\n"},
	"go":         {file: "main.go", manifest: "go.mod", manifestContent: "module snippet\n\ngo 1.22\n\nrequire github.com/openai/openai-go v1.0.0\n"},
	"java": {file: "Main.java", manifest: "pom.xml", manifestContent: `<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>snippet</groupId>
  <artifactId>snippet</artifactId>
  <version>0</version>
  <dependencies>
    <dependency>
      <groupId>com.openai</groupId>
      <artifactId>openai-java</artifactId>
      <version>0</version>
    </dependency>
  </dependencies>
</project>
`},
}

func checkLanguageNames() string {
	names := make([]string, 0, len(checkLanguages))
	for name := range checkLanguages {
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// validate checks the input and config before anything is sent, so CheckCmd
// can reject them before logging in. It returns the snippet's language.
func (in CheckInput) validate(cfg *config.Config) (checkLanguage, error) {
	if in.Snippet == "" {
		return checkLanguage{}, fmt.Errorf("no snippet provided")
	}
	lang, ok := checkLanguages[strings.ToLower(in.Language)]
	if !ok {
		return checkLanguage{}, fmt.Errorf("unsupported language %q: use one of %s", in.Language, checkLanguageNames())
	}
	if cfg.SelfHostedPricing() {
		return checkLanguage{}, fmt.Errorf("check needs Infracost Cloud for the org's policies, and INFRACOST_CLI_PRICING_API_KEY is set")
	}
	return lang, nil
}

// Check writes the snippet to a temporary directory, scans it against the
// org's policies, records the run in telemetry, and returns the failing
// policies.
//
// Unlike Price, the run isn't cached: Check returns everything it found, and
// an agent may call it again and again while fixing a snippet, which
// shouldn't replace the latest scan the inspect tools read.
//
// Authentication and org resolution are the caller's responsibility, as for
// Price. `outputFormat` is the label recorded on the infracost-run telemetry
// event.
func Check(ctx context.Context, cfg *config.Config, source oauth2.TokenSource, in CheckInput, outputFormat string) (CheckResult, error) {
	lang, err := in.validate(cfg)
	if err != nil {
		return CheckResult{}, err
	}

	files := map[string]string{lang.file: in.Snippet}
	if lang.appCode() {
		files[lang.manifest] = lang.manifestContent
	}
	output, err := scanSnippet(ctx, cfg, source, nil, snippetScan{
		Files:        files,
		OutputFormat: outputFormat,
		CheckRunParameters: func(rp dashboard.RunParameters) error {
			if lang.appCode() && !pkgscanner.AIEnabled(rp.FeatureFlags) {
				return fmt.Errorf("AI policies aren't enabled for this organization, so there is nothing to check %s code against", in.Language)
			}
			return nil
		},
	})
	if err != nil {
		return CheckResult{}, err
	}
	return toCheckResult(output), nil
}

// checkLevel is the level the PR check gives a policy's failures: they block
// it when the policy is in the PR comment and set to block.
func checkLevel(includeInComment, block bool) string {
	if includeInComment && block {
		return checkLevelBlock
	}
	return checkLevelWarn
}

func toCheckResult(o *format.Output) CheckResult {
	issues := []CheckIssue{}
	for _, p := range o.Projects {
		for _, r := range p.FinopsResults {
			level := checkLevel(r.IncludeInPullRequestComment, r.BlockPullRequest)
			for _, fr := range r.FailingResources {
				issue := CheckIssue{
					Kind:       checkKindFinops,
					PolicyID:   r.PolicyID,
					PolicyName: r.PolicyName,
					PolicySlug: r.PolicySlug,
					Level:      level,
					Message:    r.PolicyMessage,
					Address:    fr.Name,
					Line:       fr.Line,
				}
				descriptions := make([]string, 0, len(fr.Issues))
				for _, iss := range fr.Issues {
					if iss.Description != "" {
						descriptions = append(descriptions, iss.Description)
					}
				}
				issue.Description = strings.Join(descriptions, "\n")
				issues = append(issues, issue)
			}
		}
		for _, r := range p.TaggingResults {
			level := checkLevel(r.IncludeInPullRequestComment, r.BlockPullRequest)
			for _, fr := range r.FailingResources {
				issues = append(issues, CheckIssue{
					Kind:        checkKindTagging,
					PolicyID:    r.PolicyID,
					PolicyName:  r.PolicyName,
					Level:       level,
					Message:     r.Message,
					Description: describeTaggingFailure(fr, r.TagSchema),
					Address:     fr.Address,
					Line:        fr.Line,
				})
			}
		}
	}
	slices.SortStableFunc(issues, func(a, b CheckIssue) int {
		if a.Level != b.Level {
			if a.Level == checkLevelBlock {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Line, b.Line)
	})
	return CheckResult{Issues: issues}
}

// describeTaggingFailure says what is wrong with a resource's tags, and what
// the policy's schema allows for each invalid tag.
func describeTaggingFailure(r format.FailingTaggingResourceOutput, schema []format.TagSchemaEntry) string {
	var parts []string
	if len(r.MissingMandatoryTags) > 0 {
		parts = append(parts, fmt.Sprintf("Missing mandatory tags: %s.", strings.Join(r.MissingMandatoryTags, ", ")))
	}
	for _, t := range r.InvalidTags {
		part := fmt.Sprintf("Tag %q has an invalid value %q.", t.Key, t.Value)
		if t.Value == "" {
			part = fmt.Sprintf("Tag %q is empty.", t.Key)
		}
		switch i := slices.IndexFunc(schema, func(e format.TagSchemaEntry) bool { return e.Key == t.Key }); {
		case t.Suggestion != "":
			part += fmt.Sprintf(" Use %q.", t.Suggestion)
		case i >= 0 && len(schema[i].ValidValues) > 0:
			part += fmt.Sprintf(" Use one of: %s.", strings.Join(schema[i].ValidValues, ", "))
		case i >= 0 && schema[i].ValidRegex != "":
			part += fmt.Sprintf(" Use a value matching %s.", schema[i].ValidRegex)
		}
		parts = append(parts, part)
	}
	for _, p := range r.PropagationProblems {
		parts = append(parts, fmt.Sprintf("Tags %s aren't propagated: set %s to one of %s.",
			strings.Join(p.AffectedTags, ", "), p.Attribute, strings.Join(p.ValidSources, ", ")))
	}
	return strings.Join(parts, "\n")
}

// CheckCmd builds the cobra command. It reads the snippet from stdin,
// authenticates, resolves the active org, then calls Check and renders the
// result based on --json / --llm.
func CheckCmd(cfg *config.Config) *cobra.Command {
	var in CheckInput
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Read a snippet from stdin and check it against the organization's policies",
		Long: "Read a snippet of Terraform or application code from stdin and check it against the organization's " +
			"policies before it is written, as the pull request check would. Prints each failing policy and whether " +
			"it would block the pull request.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snippet, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("failed to read snippet from stdin: %w", err)
			}
			in.Snippet = string(snippet)
			if _, err := in.validate(cfg); err != nil {
				return err
			}

			outputFormat := "text"
			switch {
			case cfg.LLM.Value:
				outputFormat = "llm"
			case cfg.JSON.Value:
				outputFormat = "json"
			}

			source, err := cfg.Auth.Token(cmd.Context())
			if err != nil {
				return fmt.Errorf("failed to log in: %w", err)
			}
			if err := resolveOrg(cmd.Context(), cfg, source); err != nil {
				return err
			}

			var result CheckResult
			if err := ui.RunWithSpinnerErr(cmd.Context(), "Checking...", "Check complete", func(ctx context.Context) error {
				var checkErr error
				result, checkErr = Check(ctx, cfg, source, in, outputFormat)
				return checkErr
			}); err != nil {
				return err
			}
			return writeStructured(cfg, os.Stdout, result, checkRenderers())
		},
	}
	cmd.Hidden = true
	cmd.Flags().StringVar(&in.Language, "language", "", "The snippet's language: "+checkLanguageNames())
	_ = cmd.MarkFlagRequired("language")
	return cmd
}

func checkRenderers() Renderers[CheckResult] {
	return Renderers[CheckResult]{
		Human: renderCheckHuman,
		JSON:  renderCheckJSON,
		// Like policies, the result is small and flat, so the LLM and JSON
		// renderers emit the same shape.
		LLM: renderCheckJSON,
	}
}

func renderCheckHuman(w io.Writer, r CheckResult) error {
	_, _ = fmt.Fprintln(w)
	if len(r.Issues) == 0 {
		_, _ = fmt.Fprintln(w, ui.Positive("✓ No policy issues found."))
		return nil
	}
	for i, issue := range r.Issues {
		if i > 0 {
			_, _ = fmt.Fprintln(w)
		}
		label := "⚠️ " + issue.PolicyName
		if issue.Level == checkLevelBlock {
			label = "❌ " + issue.PolicyName + " (blocking)"
		}
		_, _ = fmt.Fprintln(w, ui.Bold(label))
		location := issue.Address
		if issue.Line > 0 {
			location = fmt.Sprintf("line %d: %s", issue.Line, issue.Address)
		}
		_, _ = fmt.Fprintf(w, "   %s\n", ui.Muted(location))
		description := issue.Description
		if description == "" {
			description = issue.Message
		}
		for _, line := range strings.Split(description, "\n") {
			_, _ = fmt.Fprintf(w, "   %s\n", line)
		}
	}
	return nil
}

func renderCheckJSON(w io.Writer, r CheckResult) error {
	body, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to write JSON output: %w", err)
	}
	_, err = fmt.Fprintln(w, string(body))
	return err
}
