package cmds

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/infracost/cli/internal/config"
	"github.com/infracost/cli/internal/ui"
	"github.com/infracost/cli/pkg/plugins"
	"github.com/spf13/cobra"
)

func PluginsCmd(cfg *config.Config) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugin",
		Short: "Manage Infracost plugins",
	}
	cmd.AddCommand(pluginsListCmd(cfg))
	cmd.AddCommand(pluginsUpdateCmd(cfg))
	cmd.AddCommand(pluginsInstallCmd(cfg))
	cmd.AddCommand(pluginsUninstallCmd(cfg))
	return cmd
}

func pluginListCell(value string, width int) string {
	return fmt.Sprintf("%-*s", width, value)
}

func printPluginListGroup(title, pluginType string, items []plugins.ListItem) {
	fmt.Println(ui.Bold(title + ":"))
	for _, plugin := range items {
		if plugin.Type != pluginType {
			continue
		}

		version := plugin.Version
		if !plugin.Installed {
			fmt.Printf("  %s %s\n",
				ui.Accent(pluginListCell(plugin.Name, 34)),
				ui.Muted("not installed"),
			)
			continue
		}
		if version == "" {
			version = "unknown"
		}

		marker := ""
		switch plugin.Source {
		case plugins.SourceRegistry:
			marker = " " + ui.Muted("(registry)")
		case plugins.SourceManual:
			marker = " " + ui.Muted("(manual)")
		}

		fmt.Printf("  %s %s%s\n",
			ui.Accent(pluginListCell(plugin.Name, 34)),
			version,
			marker,
		)
	}
}

func printPluginList(cfg *config.Config) {
	fmt.Println()
	ui.Heading("Plugins")
	fmt.Printf("%s %s\n\n", ui.Muted("Path:"), ui.Muted(cfg.Plugins.PluginDir()))

	items := cfg.Plugins.List()
	printPluginListGroup("Parsers", "parser", items)
	fmt.Println()
	printPluginListGroup("Providers", "provider", items)
}

func pluginsListCmd(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List Infracost parser and provider plugins",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			printPluginList(cfg)
			return nil
		},
	}
}

func pluginsUpdateCmd(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Update all Infracost plugins to the latest version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Per-plugin download lines nest above this spinner, which resolves
			// to "Plugins up to date." — the only output when everything was
			// already current.
			return ui.RunWithSpinnerErr(cmd.Context(), "Updating plugins...", "Plugins up to date.", func(ctx context.Context) error {
				return cfg.Plugins.UpdatePlugins(ctx)
			})
		},
	}
}

func pluginsInstallCmd(cfg *config.Config) *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "install <name>[@version]",
		Short: "Install a plugin from the Infracost plugin registry",
		Long: "Install a plugin from the Infracost plugin registry.\n\n" +
			"Downloads a prebuilt, checksum-verified binary into the plugin directory —\n" +
			"no Go toolchain needed. By default the registry's latest published version\n" +
			"is installed; <name>@<version> pins a specific version, which `plugin update`\n" +
			"then leaves alone.",
		Example: "  infracost plugin install crossplane\n" +
			"  infracost plugin install crossplane@v0.2.0",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, wantVersion, _ := strings.Cut(args[0], "@")

			resolved, err := cfg.Plugins.ResolveRegistryInstall(cmd.Context(), key, wantVersion)
			if err != nil {
				return err
			}

			if !resolved.Manifest.Official && !yes {
				ok, err := confirmCommunityPlugin(resolved)
				if err != nil {
					return err
				}
				if !ok {
					ui.Step("Install cancelled")
					return nil
				}
			}

			if _, err := cfg.Plugins.InstallResolved(cmd.Context(), resolved); err != nil {
				return err
			}

			fmt.Println()
			ui.Successf("Installed %s plugin %s %s", resolved.Manifest.Type, resolved.Manifest.Name, resolved.Version)
			ui.Stepf("Run `infracost plugin list` to see it, or `infracost scan` to use it")
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt for community plugins")
	return cmd
}

// confirmCommunityPlugin shows the issue-211 warning for plugins that aren't
// maintained by Infracost and asks the user to confirm the install.
func confirmCommunityPlugin(resolved *plugins.RegistryInstall) (bool, error) {
	manifest := resolved.Manifest

	maintainers := strings.Join(manifest.Maintainers, ", ")
	if maintainers == "" {
		maintainers = "its community maintainers"
	}

	lines := []string{
		ui.Bold(ui.Caution("WARNING: community plugin")),
		"",
		fmt.Sprintf("%s is maintained by %s, not by Infracost.", ui.Bold(manifest.Name), maintainers),
		"Registry entries are reviewed, but the plugin binary runs with your",
		"user's permissions and can read any file your scans can.",
		"",
		fmt.Sprintf("Source:   %s", manifest.Homepage),
		fmt.Sprintf("Version:  %s (%s)", resolved.Version, manifest.Type),
	}
	fmt.Println()
	fmt.Print(ui.Box(strings.Join(lines, "\n")))
	fmt.Println()

	if !ui.IsInteractive() {
		return false, fmt.Errorf("cannot confirm a community plugin install in a non-interactive terminal — re-run with --yes to skip the confirmation prompt")
	}

	var confirm bool
	err := huh.NewConfirm().
		Title(fmt.Sprintf("Install %s %s?", manifest.Name, resolved.Version)).
		Affirmative("Yes").
		Negative("No").
		Value(&confirm).
		WithTheme(ui.BrandTheme()).
		Run()
	if err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return false, nil
		}
		return false, err
	}
	return confirm, nil
}

func pluginsUninstallCmd(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall <name>",
		Short: "Uninstall a plugin installed from the Infracost plugin registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			receipt, err := cfg.Plugins.UninstallRegistryPlugin(args[0])
			if err != nil {
				return err
			}
			ui.Successf("Uninstalled %s (was %s)", receipt.Key, receipt.Version)
			return nil
		},
	}
}
