package cmds

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/infracost/cli/internal/api"
	"github.com/infracost/cli/internal/api/dashboard"
	"github.com/infracost/cli/internal/api/events"
	"github.com/infracost/cli/internal/cache"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/infracost/cli/internal/scanner"
	"github.com/infracost/cli/internal/vcs"
	"github.com/infracost/cli/pkg/logging"
	pkgscanner "github.com/infracost/cli/pkg/scanner"
	"golang.org/x/oauth2"
)

// defaultSnippetFilename is the name a snippet is written as when the caller
// doesn't give one: `price` has always priced Terraform.
const defaultSnippetFilename = "main.tf"

// snippetFilenameExamples is shown wherever an agent or user picks a
// filename, so they name the snippet as it would be named in the repository.
const snippetFilenameExamples = "main.tf, terragrunt.hcl, template.yaml (CloudFormation), deployment.yaml (Kubernetes), " +
	"azuredeploy.json (ARM), or app.py / index.ts / main.go / Main.java for application code"

// stubManifest is written next to an application code snippet so the appcode
// parser claims the directory: it only claims one whose manifest lists an AI
// SDK. Which SDK doesn't change what is found, since the parser detects calls
// from the snippet's own imports.
type stubManifest struct {
	name, content string
}

var (
	npmManifest = stubManifest{"package.json", `{"dependencies":{"openai":"*"}}` + "\n"}

	// appCodeManifests maps the extension of each source file the appcode
	// parser reads to the stub manifest for its ecosystem.
	appCodeManifests = map[string]stubManifest{
		".py":  {"requirements.txt", "openai\n"},
		".js":  npmManifest,
		".jsx": npmManifest,
		".mjs": npmManifest,
		".cjs": npmManifest,
		".ts":  npmManifest,
		".tsx": npmManifest,
		".mts": npmManifest,
		".cts": npmManifest,
		".go":  {"go.mod", "module snippet\n\ngo 1.22\n\nrequire github.com/openai/openai-go v1.0.0\n"},
		".java": {"pom.xml", `<project>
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
)

// validateSnippetFilename checks the filename is a plain file name, so the
// snippet is written inside the temporary directory.
func validateSnippetFilename(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return fmt.Errorf("invalid filename %q: give a file name without a directory, such as %s", name, snippetFilenameExamples)
	}
	return nil
}

// appCodeManifest returns the stub manifest for a snippet with this filename,
// and whether it is application code, scanned by the appcode parser.
func appCodeManifest(filename string) (stubManifest, bool) {
	m, ok := appCodeManifests[strings.ToLower(filepath.Ext(filename))]
	return m, ok
}

// isAppCode reports whether a snippet with this filename is application code.
func isAppCode(filename string) bool {
	_, ok := appCodeManifest(filename)
	return ok
}

// snippetFiles returns the files written for a snippet: the snippet itself,
// and for application code a stub manifest.
func snippetFiles(filename, content string) map[string]string {
	files := map[string]string{filename: content}
	if m, ok := appCodeManifest(filename); ok {
		files[m.name] = m.content
	}
	return files
}

// snippetScan is a scan of a snippet that isn't on disk, as `price` and
// `check` do: it is written to a temporary directory, scanned, and removed.
type snippetScan struct {
	// Filename is the name the snippet is written as. The parsers pick the
	// format from it and the content, so it should be the name the file
	// would have in the repository. Empty is defaultSnippetFilename.
	Filename string
	// Content is the snippet.
	Content string
	// Currency is the ISO 4217 code prices are rendered in. Empty falls
	// through to the scanner's default.
	Currency string
	// OutputFormat is the label recorded on the infracost-run telemetry event.
	OutputFormat string
}

// scanSnippet writes the snippet to a temporary directory, scans it, records
// the run in telemetry, and returns the result. With a store, the run is also
// diffed against the store's latest run and written to it; a nil store leaves
// the cache alone.
//
// It returns an error, rather than an empty result, when the snippet is
// application code and the org doesn't have AI policies, or when no parser
// recognizes the file.
//
// Authentication and org resolution are the caller's responsibility: `source`
// and `cfg.OrgID` must be populated before calling it. With self-hosted
// pricing, run parameters stay zero-valued, so no policies or usage defaults
// apply.
func scanSnippet(ctx context.Context, cfg *config.Config, source oauth2.TokenSource, store cache.Store, in snippetScan) (*format.Output, error) {
	dir, err := os.MkdirTemp("", "infracost-snippet-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	filename := in.Filename
	if filename == "" {
		filename = defaultSnippetFilename
	}
	if err := validateSnippetFilename(filename); err != nil {
		return nil, err
	}
	for name, content := range snippetFiles(filename, in.Content) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return nil, fmt.Errorf("failed to write %s to temporary directory: %w", name, err)
		}
	}

	repositoryURL := vcs.GetRemoteURL(dir)
	branchName := vcs.GetCurrentBranch(dir)

	var runParameters dashboard.RunParameters
	if cfg.SelfHostedPricing() {
		if err := cfg.ValidateSelfHostedPricing(); err != nil {
			return nil, err
		}
		logging.Infof("INFRACOST_CLI_PRICING_API_KEY is set: pricing against the self-hosted pricing API only; Infracost Cloud features are disabled")
	} else {
		client := cfg.Dashboard.Client(api.Client(ctx, source, cfg.OrgID))
		var rpErr error
		runParameters, rpErr = client.RunParameters(ctx, repositoryURL, branchName)
		if rpErr != nil {
			return nil, fmt.Errorf("failed to retrieve run parameters: %w", rpErr)
		}
		if cfg.Org == "" {
			cfg.OrgID = runParameters.OrganizationID
		}
	}
	if isAppCode(filename) && cfg.SelfHostedPricing() {
		return nil, fmt.Errorf("%s is application code, which isn't scanned with self-hosted pricing (INFRACOST_CLI_PRICING_API_KEY is set)", filename)
	}
	if isAppCode(filename) && !pkgscanner.AIEnabled(runParameters.FeatureFlags) {
		return nil, fmt.Errorf("%s is application code, which is only scanned for organizations with AI policies, and this organization doesn't have them", filename)
	}

	events.RegisterMetadata("orgId", cfg.OrgID)
	events.RegisterMetadata("repoId", repositoryURL)
	events.RegisterMetadata("branchId", branchName)

	s := &scanner.Scanner{
		Plugins:         &cfg.Plugins,
		Logging:         cfg.Logging,
		Dashboard:       cfg.Dashboard,
		Currency:        in.Currency,
		PricingEndpoint: cfg.PricingEndpoint,
		CostdevEndpoint: cfg.CostdevEndpoint,
		PricingAPIKey:   cfg.PricingAPIKey,
		FetchAuth:       scanner.SSHFetchAuthFromValue(cfg.SSHKeyFile),
	}
	startTime := time.Now()
	result, err := s.Scan(ctx, runParameters, dir, branchName, source, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to scan target: %w", err)
	}
	runSeconds := time.Since(startTime).Seconds()
	if len(result.Projects) == 0 {
		return nil, fmt.Errorf("no parser recognized %s: name the snippet as the file would be named in the repository, such as %s", filename, snippetFilenameExamples)
	}

	output := format.ToOutput(result)
	trimSnippetDir(&output, dir)

	tracker := cfg.Events.Tracker(api.Client(ctx, source, cfg.OrgID))

	if store != nil {
		// Diff against the previous cached result to detect fixed policy violations.
		if prev, err := store.Latest(true); err != nil {
			logging.Infof("could not load previous run data: %v", err)
		} else {
			logging.Infof("found previous run data in cache")
			output.TrackDiff(ctx, tracker, prev)
		}

		if err := store.Write(dir, &output); err != nil {
			logging.Warn("failed to cache results: " + err.Error())
		}
	}

	output.TrackRun(ctx, tracker, runSeconds, in.OutputFormat, nil)

	return &output, nil
}

// trimSnippetDir removes the temporary directory from diagnostics, so they
// name the snippet's file (main.tf:1,1-25) rather than a path the caller
// never saw.
func trimSnippetDir(o *format.Output, dir string) {
	dirs := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
		// On macOS the temporary directory is under a symlink (/var ->
		// /private/var), and plugins may report either form. The resolved
		// form goes first: the other is often a suffix of it.
		dirs = []string{resolved, dir}
	}
	trim := func(s string) string {
		for _, d := range dirs {
			s = strings.ReplaceAll(s, d+string(filepath.Separator), "")
			s = strings.ReplaceAll(s, d, ".")
		}
		return s
	}
	for i := range o.Projects {
		for j := range o.Projects[i].Diagnostics {
			d := &o.Projects[i].Diagnostics[j]
			d.Message = trim(d.Message)
			d.Location = trim(d.Location)
		}
	}
}
