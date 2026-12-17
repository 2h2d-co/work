package work

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

type remoteRunnerFunc func(ctx context.Context, host string, allocateTTY bool, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error

// App holds process-wide CLI settings shared by work commands.
type App struct {
	configPath     string
	host           string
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
	app := &App{
		version: version,
		stdin:   os.Stdin,
		out:     os.Stdout,
		errOut:  os.Stderr,
	}
	return app.buildRootCommand()
}

// CommandRequestedJSON reports whether --json was requested on the executed
// command or in raw CLI arguments prior to any `--` separator.
func CommandRequestedJSON(executed *cobra.Command, args []string) bool {
	if executed != nil {
		if flag := executed.Flags().Lookup("json"); flag != nil && flag.Changed {
			return flag.Value.String() == "true"
		}
	}
	jsonRequested := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--json" {
			jsonRequested = true
			continue
		}
		if strings.HasPrefix(arg, "--json=") {
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--json="))
			jsonRequested = strings.EqualFold(val, "true") || val == "1"
		}
	}
	return jsonRequested
}

// Execute runs the work CLI with the provided arguments and I/O streams,
// emits either a structured JSON error envelope (when --json was requested)
// or a plain error line to errOut on failure, and returns the process exit code.
func Execute(version string, args []string, stdin io.Reader, out io.Writer, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := &App{
		version: version,
		stdin:   stdin,
		out:     out,
		errOut:  errOut,
	}
	return app.executeContext(ctx, args)
}

func (a *App) execute(args []string) int {
	return a.executeContext(context.Background(), args)
}

func (a *App) executeContext(ctx context.Context, args []string) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if a.stdin == nil {
		a.stdin = os.Stdin
	}
	decoded, err := decodeArgv64IfPresent(args)
	if err != nil {
		return WriteCLIError(a.errOut, err, CommandRequestedJSON(nil, args))
	}
	host, hasHost, configPath, hasConfig, forwarded, err := extractHostFlag(decoded)
	if err != nil {
		return WriteCLIError(a.errOut, err, CommandRequestedJSON(nil, decoded))
	}
	if hasHost {
		if runErr := a.runRemoteArgv(ctx, host, configPath, hasConfig, forwarded); runErr != nil {
			if IsAlreadyReportedError(runErr) {
				return ExitCodeForError(runErr)
			}
			return WriteCLIError(a.errOut, runErr, CommandRequestedJSON(nil, forwarded))
		}
		return ExitSuccess
	}

	cmd := a.buildRootCommand()
	if decoded == nil {
		decoded = []string{}
	}
	cmd.SetArgs(decoded)
	executed, err := cmd.ExecuteContextC(ctx)
	if err == nil {
		return ExitSuccess
	}
	jsonMode := CommandRequestedJSON(executed, decoded)
	return WriteCLIError(a.errOut, err, jsonMode)
}

const (
	commandGroupSessions  = "sessions"
	commandGroupWorkspace = "workspace"
	commandGroupSetup     = "setup"
)

func addGroupedCommand(root *cobra.Command, groupID string, cmd *cobra.Command) {
	cmd.GroupID = groupID
	root.AddCommand(cmd)
}

func (a *App) buildRootCommand() *cobra.Command {
	if a.stdin == nil {
		a.stdin = os.Stdin
	}

	root := &cobra.Command{
		Use:           "work",
		Short:         "Run coding-agent work inside isolated containers",
		Long:          "work creates isolated container sessions with objects-only private Git repositories, canonical container paths, airgapped bundle review and extraction, permission profiles, loopback port publishing, dual Docker and Apple container runtime support, and verbatim remote SSH forwarding.",
		Version:       a.version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.PersistentFlags().StringVar(&a.configPath, "config", "", "config file path (overrides WORK_CONFIG; default $XDG_CONFIG_HOME/work/config.toml or ~/.config/work/config.toml)")
	root.PersistentFlags().StringVar(&a.host, "host", "", "run command on a remote SSH host or configured host alias")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "print diagnostics to stderr")
	root.PersistentFlags().BoolVar(&a.debug, "debug", false, "print diagnostics plus extra debug details to stderr")

	root.AddGroup(
		&cobra.Group{ID: commandGroupSessions, Title: "Session Lifecycle:"},
		&cobra.Group{ID: commandGroupWorkspace, Title: "Workspace & Git:"},
		&cobra.Group{ID: commandGroupSetup, Title: "Setup & Diagnostics:"},
	)

	// Session Lifecycle
	addGroupedCommand(root, commandGroupSessions, a.newOnCommand())
	addGroupedCommand(root, commandGroupSessions, a.newForkCommand())
	addGroupedCommand(root, commandGroupSessions, a.newResumeCommand())
	addGroupedCommand(root, commandGroupSessions, a.newExecCommand())
	addGroupedCommand(root, commandGroupSessions, a.newStopCommand())
	addGroupedCommand(root, commandGroupSessions, a.newListCommand())
	addGroupedCommand(root, commandGroupSessions, a.newStatusCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPathCommand())
	addGroupedCommand(root, commandGroupSessions, a.newRemoveCommand())
	addGroupedCommand(root, commandGroupSessions, a.newRestoreCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPurgeCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPruneCommand())

	// Workspace & Git
	addGroupedCommand(root, commandGroupWorkspace, a.newAttachCommand())
	addGroupedCommand(root, commandGroupWorkspace, a.newDiffCommand())
	addGroupedCommand(root, commandGroupWorkspace, a.newFetchCommand())

	// Setup & Diagnostics
	addGroupedCommand(root, commandGroupSetup, a.newInitCommand())
	addGroupedCommand(root, commandGroupSetup, a.newImageCommand())
	addGroupedCommand(root, commandGroupSetup, a.newDoctorCommand())

	root.AddCommand(newCompletionCommand(root))
	root.AddCommand(a.newManCommand(root))
	return root
}

func (a *App) loadConfig() (*Config, error) {
	cfg, err := LoadConfig(a.configPath)
	if err != nil {
		return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	if !cfg.Exists {
		return nil, newCLIError(ExitUsage, ErrCodeConfigError, fmt.Sprintf("work config not found at %s; run `work init`", cfg.Path), nil)
	}
	a.verbosef("config: %s", cfg.Path)
	return cfg, nil
}

func (a *App) loadConfigAndStore() (*Config, *sessionStore, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, nil, err
	}
	store, err := a.openConfiguredStore(cfg)
	if err != nil {
		return nil, nil, err
	}
	return cfg, store, nil
}

func (a *App) openConfiguredStore(cfg *Config) (*sessionStore, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	return openSessionStore(stateRoot)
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
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("unsupported shell %q", args[0]), nil)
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
