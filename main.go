package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	analytics "github.com/infracost/analytics-go"
	"github.com/infracost/cli/internal/api"
	"github.com/infracost/cli/internal/api/events"
	"github.com/infracost/cli/internal/cmds"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/format"
	"github.com/infracost/cli/internal/ui"
	"github.com/infracost/cli/internal/update"
	"github.com/infracost/cli/pkg/config/process"
	"github.com/infracost/cli/pkg/scanner"
	"github.com/infracost/cli/pkg/stacktrace"
	"github.com/infracost/cli/version"
	"github.com/infracost/cliux/prompt"
	"github.com/infracost/go-proto/pkg/diagnostic"
	parserpb "github.com/infracost/proto/gen/go/infracost/parser"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// runTrackedCommands lists commands that fire their own infracost-run event
// and should therefore be excluded from the generic infracost-command event.
var runTrackedCommands = map[string]bool{
	"scan":    true,
	"price":   true,
	"check":   true,
	"inspect": true,
}

var localCommandPaths = map[string]bool{
	"infracost plugins":      true,
	"infracost plugins list": true,
}

// boundedErrorCommandPaths lists commands whose raw error text names local
// paths and user config. They report a fixed label instead.
var boundedErrorCommandPaths = map[string]bool{
	"infracost setup":    true,
	"infracost ci setup": true,
}

// hasBoundedErrors falls back to the raw args because commandPath is only
// registered in PersistentPreRun, which a flag-parse failure never reaches.
func hasBoundedErrors() bool {
	if path, ok := events.GetMetadata[string]("commandPath"); ok {
		return boundedErrorCommandPaths[path]
	}
	for path := range boundedErrorCommandPaths {
		if strings.HasPrefix(strings.Join(os.Args, " "), path+" ") || strings.Join(os.Args, " ") == path {
			return true
		}
	}
	return false
}

// reportedError strips the scan wrapping from a run-quota failure so the
// pricing API's message, which names the contact address, is what the user sees.
func reportedError(err error) error {
	var quotaErr *scanner.RunQuotaExceededError
	if errors.As(err, &quotaErr) {
		return quotaErr
	}
	return err
}

// agentNagSkipCommands lists leaf commands where the outdated-agent-skill
// nag is suppressed: the setup/management commands manage skills directly
// (and leave the check cache mid-flux), and `update` already prints its own
// notice. Keyed by cobra's cmd.Name() (the leaf), matching how the
// "command" metadata is registered.
var agentNagSkipCommands = map[string]bool{
	"setup":  true,
	"remove": true,
	"status": true,
	"update": true,
}

// telemetryFlagAllowlist names the flags whose VALUES (not just whether
// they were set) we record on infracost-command / infracost-run events.
// Includes the discriminating flags users explicitly pick (policy,
// budget, etc.) plus the new query flags so we can see which filter
// shapes are popular in practice. Path-shaped flags (--file) and
// resource-address-shaped flags (--resource) are deliberately omitted —
// they may carry customer-identifying paths or names.
func isLocalCommandPath() bool {
	path, ok := events.GetMetadata[string]("commandPath")
	return ok && localCommandPaths[path]
}

var telemetryFlagAllowlist = map[string]bool{
	"filter":         true,
	"policy":         true,
	"budget":         true,
	"guardrail":      true,
	"top":            true,
	"top-savings":    true,
	"provider":       true,
	"project":        true,
	"group-by":       true,
	"missing-tag":    true,
	"invalid-tag":    true,
	"min-cost":       true,
	"max-cost":       true,
	"summary":        true,
	"failing":        true,
	"costs-only":     true,
	"total-savings":  true,
	"addresses-only": true,
	"fields":         true,
}

func main() {
	os.Exit(run())
}

func run() (exitCode int) {
	startTime := time.Now()
	var diags *diagnostic.Diagnostics
	cfg := new(config.Config)

	// Kick off the latest-version check in parallel so it overlaps with the
	// user's command. Buffered so the goroutine can send even if we never
	// read (e.g. on panic).
	updateMessageChan := make(chan *update.Info, 1)
	go func() {
		info, err := update.CheckForUpdate(context.Background())
		if err != nil {
			updateMessageChan <- nil
			return
		}
		updateMessageChan <- info
	}()

	// Check whether any configured AI agent is running an outdated Infracost
	// skill. This can shell out to agent CLIs, so it must never block the
	// command: the nag decision falls back to the last cached result (read
	// now, instantly), and the refresh below runs in the background, only
	// updating the cache for the next run. The end-of-run read is
	// non-blocking (see below).
	cachedStaleAgents := cmds.CachedStaleAgents()
	staleAgentsChan := make(chan []cmds.StaleAgent, 1)
	go func() {
		staleAgentsChan <- cmds.RefreshStaleAgentsIfStale(context.Background())
	}()

	defer func() {
		if r := recover(); r != nil {
			tracker := cfg.Events.Tracker(api.Client(context.Background(), cfg.Auth.TokenFromCache(context.Background()), cfg.OrgID))
			// A panic value from a bounded command can carry the path or
			// config that panicked, so only its type is reported.
			panicValue := fmt.Sprintf("%T", r)
			if !hasBoundedErrors() {
				panicValue = fmt.Sprint(r)
			}
			stack := stacktrace.Sanitize(debug.Stack(), "github.com/infracost/cli/")
			_ = analytics.TrackInfracostError(context.Background(), tracker, analytics.InfracostErrorProperties{
				Error:      &panicValue,
				Stacktrace: &stack,
			})
			_, _ = fmt.Fprintf(os.Stderr, "An unexpected error occurred. This is a bug in Infracost, please report it at https://github.com/infracost/infracost/issues\n\n")
			_, _ = fmt.Fprintf(os.Stderr, "panic: %v\n\n%s\n", r, debug.Stack())
			os.Exit(1)
		}
	}()

	// hashicorp/go-plugin spawns each plugin as a child process and does not
	// kill them on parent exit — without an explicit Close the parser and
	// provider subprocesses linger after the CLI returns. Deferred after the
	// recover handler above so LIFO ordering runs Close before the
	// recover's os.Exit on panic.
	defer cfg.Plugins.Close()

	cmd := &cobra.Command{
		Use:     "infracost",
		Version: version.Version,
		Short:   "Shift FinOps Left: Prevent cloud waste and budget overruns before every deploy",
		Example: `  # First-time setup (auth, agents, IDE, CI)
  $ infracost setup

  # Scan the current directory for costs and policy violations
  $ infracost scan

  # View a summary of the latest scan results
  $ infracost inspect --summary`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			events.RegisterMetadata("command", cmd.Name())
			events.RegisterMetadata("commandPath", cmd.CommandPath())
			events.RegisterMetadata("flags", func() []string {
				var flags []string
				cmd.Flags().Visit(func(flag *pflag.Flag) {
					flags = append(flags, flag.Name)
				})
				return flags
			}())
			// Capture values for high-signal, low-PII flags so we can
			// answer "what filters / drill-downs do users actually run?"
			// from telemetry. Path-shaped flags (--file, --resource) and
			// values that may identify customer infrastructure are
			// deliberately omitted. Slice-shaped flags (--fields,
			// --group-by) are captured as actual lists rather than the
			// "[a,b,c]" Stringer output, so analytics queries can index
			// element-wise without parsing the bracketed form.
			events.RegisterMetadata("flagValues", func() map[string]any {
				out := map[string]any{}
				cmd.Flags().Visit(func(flag *pflag.Flag) {
					if !telemetryFlagAllowlist[flag.Name] {
						return
					}
					if sv, ok := flag.Value.(pflag.SliceValue); ok {
						out[flag.Name] = sv.GetSlice()
						return
					}
					out[flag.Name] = flag.Value.String()
				})
				return out
			}())

			process.Process(cfg) // set defaults and validate values etc

			if cfg.NoColor {
				ui.DisableColor()
			}
		},
	}

	cmd.AddGroup(
		&cobra.Group{ID: "setup", Title: "Setup & integrations:"},
		&cobra.Group{ID: "analyze", Title: "Analyze infrastructure:"},
		&cobra.Group{ID: "workspace", Title: "Organization settings:"},
		&cobra.Group{ID: "maintain", Title: "CLI maintenance:"},
	)

	addCmd := func(c *cobra.Command, groupID string) {
		c.GroupID = groupID
		cmd.AddCommand(c)
	}

	addCmd(cmds.Setup(cfg), "setup")
	addCmd(cmds.Auth(cfg), "setup")
	addCmd(cmds.Org(cfg), "setup")
	addCmd(cmds.Agent(cfg), "setup")
	addCmd(cmds.IDE(cfg), "setup")
	addCmd(cmds.CI(cfg), "setup")
	addCmd(cmds.PluginsCmd(cfg), "setup")

	addCmd(cmds.ScanCmd(cfg), "analyze")
	addCmd(cmds.DiffCmd(cfg), "analyze")
	addCmd(cmds.Inspect(cfg), "analyze")
	addCmd(cmds.PriceCmd(cfg), "analyze")
	addCmd(cmds.CheckCmd(cfg), "analyze")

	addCmd(cmds.PoliciesCmd(cfg), "workspace")
	addCmd(cmds.BudgetsCmd(cfg), "workspace")
	addCmd(cmds.GuardrailsCmd(cfg), "workspace")
	addCmd(cmds.FindingsCmd(cfg), "workspace")
	addCmd(cmds.TasksCmd(cfg), "workspace")
	addCmd(cmds.ActionsCmd(cfg), "workspace")

	addCmd(cmds.DoctorCmd(cfg), "maintain")
	addCmd(cmds.MCPCmd(cfg), "maintain")
	addCmd(cmds.Update(cfg), "maintain")
	addCmd(cmds.CacheCmd(cfg), "maintain")

	cmd.AddCommand(cmds.Version(cfg))

	for _, c := range cmds.Deprecated(cfg) {
		cmd.AddCommand(c)
	}

	cmds.ApplyHelpStyles(cmd)

	diags.Merge(process.PreProcess(cfg, cmd.PersistentFlags()))
	if diags.Critical().Len() > 0 {
		format.Diagnostics(diags)
		tracker := cfg.Events.Tracker(api.Client(context.Background(), cfg.Auth.TokenFromCache(context.Background()), cfg.OrgID))
		for _, diag := range diags.Critical().Unwrap() {
			message := diag.String()
			_ = analytics.TrackInfracostError(context.Background(), tracker, analytics.InfracostErrorProperties{Error: &message})
		}
		return 1
	}

	err := cmd.Execute()
	// Ctrl+C or Esc is the person's choice, not a failure to report.
	if err != nil && !errors.Is(err, prompt.ErrCancelled) {
		diags = diags.Add(diagnostic.FromError(parserpb.DiagnosticType_DIAGNOSTIC_TYPE_FAILED_OPERATION, reportedError(err)))
	}

	// Fire a lightweight infracost-command event for commands that don't
	// already emit their own infracost-run event.
	if command, ok := events.GetMetadata[string]("command"); ok && !runTrackedCommands[command] && !isLocalCommandPath() {
		tracker := cfg.Events.Tracker(api.Client(context.Background(), cfg.Auth.TokenFromCache(context.Background()), cfg.OrgID))
		props := analytics.InfracostCommandProperties{
			Command:         command,
			Success:         err == nil,
			DurationSeconds: time.Since(startTime).Seconds(),
		}
		if path, ok := events.GetMetadata[string]("commandPath"); ok {
			props.CommandPath = &path
		}
		if err != nil {
			// Classify rather than drop, so a failure before a command's own
			// outcome event still says something.
			if hasBoundedErrors() {
				kind := analytics.InfracostCommandErrorKind(cmds.CISetupErrorKind(err))
				props.ErrorKind = &kind
			} else {
				msg := err.Error()
				if len(msg) > 200 {
					msg = msg[:200]
				}
				props.ErrorMessage = &msg
			}
		}
		_ = analytics.TrackInfracostCommand(context.Background(), tracker, props)
	}

	format.Diagnostics(diags)

	// Print update notice last so it doesn't get lost above the command's
	// own output. Skip for `infracost update` itself — that command already
	// reports the version it's moving to.
	if command, ok := events.GetMetadata[string]("command"); !ok || command != "update" {
		if info := <-updateMessageChan; info != nil {
			_, _ = fmt.Fprintf(os.Stderr, "\n%s A new version of Infracost is available: %s → %s\n  %s\n",
				ui.Caution("Update:"),
				ui.Bold(version.Version),
				ui.Bold(info.LatestVersion),
				info.Cmd,
			)
		}
	}

	// Warn when a configured agent is running an outdated Infracost skill.
	// Suppressed on the agent-management / setup commands, which handle this
	// themselves and leave the cache mid-flux. The channel read is
	// non-blocking: if the background refresh isn't done we fall back to the
	// last cached result so a fast command never waits on agent scanning.
	if command, ok := events.GetMetadata[string]("command"); !ok || !agentNagSkipCommands[command] {
		staleAgents := cachedStaleAgents
		select {
		case fresh := <-staleAgentsChan:
			staleAgents = fresh
		default:
		}
		if notice := cmds.FormatStaleAgentsNotice(staleAgents); notice != "" {
			_, _ = fmt.Fprint(os.Stderr, notice)
		}
	}

	if diags.Critical().Len() > 0 {
		tracker := cfg.Events.Tracker(api.Client(context.Background(), cfg.Auth.TokenFromCache(context.Background()), cfg.OrgID))
		for _, diag := range diags.Critical().Unwrap() {
			message := diag.String()
			_ = analytics.TrackInfracostError(context.Background(), tracker, analytics.InfracostErrorProperties{Error: &message})
		}
		return 1
	}
	if errors.Is(err, prompt.ErrCancelled) {
		return 130
	}
	if err != nil {
		return 1
	}

	return 0
}
