package work

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

// App holds process-wide CLI settings shared by work commands.
type App struct {
	configPath string
	verbose    bool
	debug      bool
	version    string
	out        io.Writer
	errOut     io.Writer
}

// NewRootCommand builds the root work command tree.
func NewRootCommand(version string) *cobra.Command {
	return newRootCommand(version, os.Stdout, os.Stderr)
}

func newRootCommand(version string, out io.Writer, errOut io.Writer) *cobra.Command {
	app := &App{
		version: version,
		out:     out,
		errOut:  errOut,
	}

	root := &cobra.Command{
		Use:           "work",
		Short:         "Run coding-agent work inside isolated Apple containers",
		Long:          "work creates isolated Apple container sessions for coding-agent development while preserving project paths, Git config, and scoped Pi session state.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(app.out)
	root.SetErr(app.errOut)
	root.PersistentFlags().StringVar(&app.configPath, "config", "", "config file path (overrides WORK_CONFIG; default $XDG_CONFIG_HOME/work/config.toml or ~/.config/work/config.toml)")
	root.PersistentFlags().BoolVarP(&app.verbose, "verbose", "v", false, "print diagnostics to stderr")
	root.PersistentFlags().BoolVar(&app.debug, "debug", false, "print diagnostics plus extra debug details to stderr")

	root.AddCommand(app.newInitCommand())
	root.AddCommand(app.newOnCommand())
	root.AddCommand(app.newListCommand())
	root.AddCommand(app.newResumeCommand())
	root.AddCommand(app.newPathCommand())
	root.AddCommand(app.newRemoveCommand())
	root.AddCommand(app.newDoctorCommand())
	root.AddCommand(newCompletionCommand(root))
	root.AddCommand(app.newManCommand(root))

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

func requireAppleSilicon() error {
	if runtime.GOOS != "darwin" {
		return errors.New("work currently supports macOS only")
	}
	if runtime.GOARCH != "arm64" {
		return errors.New("work currently supports Apple Silicon only")
	}
	return nil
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
