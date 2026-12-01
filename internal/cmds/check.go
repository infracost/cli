package cmds

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/infracost/cli/internal/inspect"
	"github.com/infracost/cli/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// CheckInput is the parsed input for `check`. CheckCmd reads the snippet from
// stdin and the filename from --filename; the MCP `check` tool populates both
// from the request payload.
type CheckInput struct {
	Snippet  string `json:"snippet" jsonschema:"The source to check: infrastructure as code (Terraform, Terragrunt, CloudFormation, ARM, Kubernetes), or application code such as an LLM call you are about to write. Required."`
	Filename string `json:"filename" jsonschema:"The name the file would have in the repository, such as main.tf, terragrunt.hcl, template.yaml (CloudFormation), deployment.yaml (Kubernetes), azuredeploy.json (ARM), or app.py, index.ts, main.go or Main.java for application code. The format is detected from it and the content. A file name only, without a directory. Required."`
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
	Line        int    `json:"line,omitempty" jsonschema:"The line in the snippet where the failing resource or call starts. For a resource created by a module, the line of the module call."`
}

// CheckResult is the typed output of `check`: blocking issues first, then by
// line.
type CheckResult struct {
	Issues []CheckIssue `json:"issues"`
	// Warnings are the critical diagnostics of a snippet that was only partly
	// parsed: the issues cover what was parsed.
	Warnings []string `json:"warnings,omitempty" jsonschema:"Parts of the snippet that couldn't be parsed, so weren't checked. The issues cover the rest."`
}

// validate checks the input and config before anything is sent, so CheckCmd
// can reject them before logging in.
func (in CheckInput) validate(cfg *config.Config) error {
	if in.Snippet == "" {
		return fmt.Errorf("no snippet provided")
	}
	if in.Filename == "" {
		return fmt.Errorf("no filename provided: give the name the file would have in the repository, such as %s", snippetFilenameExamples)
	}
	if err := validateSnippetFilename(in.Filename); err != nil {
		return err
	}
	if cfg.SelfHostedPricing() {
		return fmt.Errorf("check needs Infracost Cloud for the org's policies, and INFRACOST_CLI_PRICING_API_KEY is set")
	}
	return nil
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
	if err := in.validate(cfg); err != nil {
		return CheckResult{}, err
	}

	output, err := scanSnippet(ctx, cfg, source, nil, snippetScan{
		Filename:     in.Filename,
		Content:      in.Snippet,
		OutputFormat: outputFormat,
	})
	if err != nil {
		return CheckResult{}, err
	}
	return checkOutcome(output, in.Filename)
}

// checkOutcome turns a snippet's scan into the result, or an error when
// nothing in it was checked, which an empty result would hide.
//
// The check fails only when the scan found neither resources nor issues.
// Otherwise the issues are returned with any critical diagnostics as
// warnings, so a reference to something outside the snippet doesn't hide
// what was checked.
func checkOutcome(o *format.Output, filename string) (CheckResult, error) {
	critical := criticalDiagnosticMessages(o)
	result := toCheckResult(o, filename)
	result.Warnings = critical
	if resourceCount(o) > 0 || len(result.Issues) > 0 {
		return result, nil
	}
	switch {
	case len(critical) > 0:
		return CheckResult{}, fmt.Errorf("the snippet couldn't be checked: %s", strings.Join(critical, "; "))
	case isAppCode(filename):
		return CheckResult{}, fmt.Errorf("no LLM client or call found in %s, so there was nothing to check. Test files (such as test_*.py or *.test.ts) are skipped: name the snippet as a source file", filename)
	default:
		return CheckResult{}, fmt.Errorf("no resources found in %s, so there was nothing to check", filename)
	}
}

// resourceCount is the number of resources across a scan's projects.
func resourceCount(o *format.Output) int {
	n := 0
	for _, p := range o.Projects {
		n += len(p.Resources)
	}
	return n
}

// criticalDiagnosticMessages returns a scan's critical diagnostics, each as
// "prefix: message".
func criticalDiagnosticMessages(o *format.Output) []string {
	entries := inspect.CollectDiagnostics(o, false)
	messages := make([]string, 0, len(entries))
	for _, e := range entries {
		msg := e.Diagnostic.Message
		if e.Diagnostic.Prefix != "" {
			msg = e.Diagnostic.Prefix + ": " + msg
		}
		messages = append(messages, msg)
	}
	return messages
}

// checkLevel is the level the PR check gives a policy's failures: they block
// it when the policy is in the PR comment and set to block.
func checkLevel(includeInComment, block bool) string {
	if includeInComment && block {
		return checkLevelBlock
	}
	return checkLevelWarn
}

// snippetLine is the line in the snippet to point at for a failing resource:
// for a resource created by a module, the line of the module call, since
// lines in a module's files mean nothing to the caller; otherwise its own
// line.
func snippetLine(filename, path string, line, moduleCallLine int) int {
	if path != filename && moduleCallLine > 0 {
		return moduleCallLine
	}
	return line
}

func toCheckResult(o *format.Output, filename string) CheckResult {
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
					Line:       snippetLine(filename, fr.Path, fr.Line, fr.ModuleCallLine),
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
					Line:        snippetLine(filename, fr.Path, fr.Line, fr.ModuleCallLine),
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
		Long: "Read a snippet of infrastructure as code or application code from stdin and check it against the " +
			"organization's policies before it is written, as the pull request check would. --filename is the name " +
			"the file would have in the repository; the format is detected from it and the content. Prints each " +
			"failing policy and whether it would block the pull request.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snippet, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("failed to read snippet from stdin: %w", err)
			}
			in.Snippet = string(snippet)
			if err := in.validate(cfg); err != nil {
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
	cmd.Flags().StringVar(&in.Filename, "filename", "", "The name the file would have in the repository, such as "+snippetFilenameExamples)
	_ = cmd.MarkFlagRequired("filename")
	return cmd
}

func checkRenderers() Renderers[CheckResult] {
	return Renderers[CheckResult]{
		Human: renderCheckHuman,
		JSON:  renderJSON[CheckResult],
		LLM:   renderJSON[CheckResult],
	}
}

func renderCheckHuman(w io.Writer, r CheckResult) error {
	_, _ = fmt.Fprintln(w)
	if len(r.Warnings) > 0 {
		_, _ = fmt.Fprintln(w, ui.Bold("Only part of the snippet was checked:"))
		for _, warning := range r.Warnings {
			_, _ = fmt.Fprintf(w, "   %s\n", warning)
		}
		_, _ = fmt.Fprintln(w)
	}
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
