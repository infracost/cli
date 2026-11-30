package cmds

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	"golang.org/x/oauth2"
)

// snippetScan is a scan of a snippet that isn't on disk, as `price` and
// `check` do: the files are written to a temporary directory, scanned, and
// removed.
type snippetScan struct {
	// Files maps each file's name in the temporary directory to its content.
	Files map[string]string
	// Currency is the ISO 4217 code prices are rendered in. Empty falls
	// through to the scanner's default.
	Currency string
	// OutputFormat is the label recorded on the infracost-run telemetry event.
	OutputFormat string
	// CheckRunParameters, when set, is called with the run parameters before
	// the scan. An error stops the scan and is returned.
	CheckRunParameters func(dashboard.RunParameters) error
}

// scanSnippet writes the snippet's files to a temporary directory, scans it,
// records the run in telemetry, and returns the result. With a store, the run
// is also diffed against the store's latest run and written to it; a nil
// store leaves the cache alone.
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

	for name, content := range in.Files {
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
	if in.CheckRunParameters != nil {
		if err := in.CheckRunParameters(runParameters); err != nil {
			return nil, err
		}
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

	output := format.ToOutput(result)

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
