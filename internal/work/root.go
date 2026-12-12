package work

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

type remoteRunnerFunc func(ctx context.Context, host string, allocateTTY bool, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error

// App holds process-wide CLI settings shared by work commands.
type App struct {
	configPath     string
	verbose        bool
	debug          bool
	version        string
	stdin          io.Reader
	out            io.Writer
	errOut         io.Writer
	runtimeFactory func(name string) (containerRuntime, error)
	remoteRunner   remoteRunnerFunc
}

// NewRootCommand builds the root work command tree.
func NewRootCommand(version string) *cobra.Command {
	return newRootCommand(version, os.Stdout, os.Stderr)
}

func newRootCommand(version string, out io.Writer, errOut io.Writer) *cobra.Command {
	app := &App{
		version: version,
		stdin:   os.Stdin,
		out:     out,
		errOut:  errOut,
	}
	return app.buildRootCommand()
}

func (a *App) buildRootCommand() *cobra.Command {
	if a.stdin == nil {
		a.stdin = os.Stdin
	}

	root := &cobra.Command{
		Use:           "work",
		Short:         "Run coding-agent work inside isolated containers",
		Long:          "work creates isolated container sessions with lazy Git worktrees, canonical container paths, dual Docker and Apple container runtime support, and remote SSH host dispatch.",
		Version:       a.version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.PersistentFlags().StringVar(&a.configPath, "config", "", "config file path (overrides WORK_CONFIG; default $XDG_CONFIG_HOME/work/config.toml or ~/.config/work/config.toml)")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "print diagnostics to stderr")
	root.PersistentFlags().BoolVar(&a.debug, "debug", false, "print diagnostics plus extra debug details to stderr")

	root.AddCommand(a.newInitCommand())
	root.AddCommand(a.newOnCommand())
	root.AddCommand(a.newAttachCommand())
	root.AddCommand(a.newResumeCommand())
	root.AddCommand(a.newStopCommand())
	root.AddCommand(a.newExecCommand())
	root.AddCommand(a.newListCommand())
	root.AddCommand(a.newStatusCommand())
	root.AddCommand(a.newDiffCommand())
	root.AddCommand(a.newPathCommand())
	root.AddCommand(a.newRemoveCommand())
	root.AddCommand(a.newPruneCommand())
	root.AddCommand(a.newImageCommand())
	root.AddCommand(a.newDoctorCommand())
	root.AddCommand(newCompletionCommand(root))
	root.AddCommand(a.newManCommand(root))

	return root
}

func (a *App) loadConfig() (*Config, error) {
	cfg, err := LoadConfig(a.configPath)
	if err != nil {
		return nil, err
	}
	if !cfg.Exists {
		return nil, fmt.Errorf("work config not found at %s; run `work init`", cfg.Path)
	}
	a.verbosef("config: %s", cfg.Path)
	return cfg, nil
}

func (a *App) verbosef(format string, args ...any) {
	if !a.verbose && !a.debug {
		return
	}
	_, _ = fmt.Fprintf(a.errOut, "work: "+format+"\n", args...)
}

func newCompletionCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:   "completion [bash|zsh|fish|powershell]",
		Short: "Generate shell completion scripts",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch args[0] {
			case "bash":
				return root.GenBashCompletionV2(cmd.OutOrStdout(), true)
			case "zsh":
				return root.GenZshCompletion(cmd.OutOrStdout())
			case "fish":
				return root.GenFishCompletion(cmd.OutOrStdout(), true)
			case "powershell":
				return root.GenPowerShellCompletion(cmd.OutOrStdout())
			default:
				return fmt.Errorf("unsupported shell %q", args[0])
			}
		},
	}
}

func (a *App) newManCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:   "man DIR",
		Short: "Generate man pages",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := os.MkdirAll(args[0], 0o750); err != nil {
				return err
			}
			header := &doc.GenManHeader{
				Title:   "WORK",
				Section: "1",
				Source:  "work " + a.version,
				Manual:  "Work Manual",
			}
			return doc.GenManTree(root, header, args[0])
		},
	}
}
