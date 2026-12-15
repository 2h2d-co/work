package work

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

type remoteRunnerFunc func(ctx context.Context, host string, allocateTTY bool, args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) error

// App holds process-wide CLI settings shared by work commands.
type App struct {
	configPath      string
	host            string
	verbose         bool
	debug           bool
	clientProtocol  int
	version         string
	stdin           io.Reader
	out             io.Writer
	errOut          io.Writer
	runtimeFactory  func(name string) (containerRuntime, error)
	remoteRunner    remoteRunnerFunc
	sshControlCheck sshControlCheckFunc
	hookTrustCheck  hookTrustFunc
}

// NewRootCommand builds the root work command tree.
func NewRootCommand(version string) *cobra.Command {
	return newRootCommand(version, os.Stdout, os.Stderr)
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
	app := &App{
		version: version,
		stdin:   stdin,
		out:     out,
		errOut:  errOut,
	}
	return app.execute(args)
}

func (a *App) execute(args []string) int {
	cmd := a.buildRootCommand()
	if args == nil {
		args = []string{}
	}
	cmd.SetArgs(args)
	executed, err := cmd.ExecuteC()
	if err == nil {
		return ExitSuccess
	}
	jsonMode := CommandRequestedJSON(executed, args)
	return WriteCLIError(a.errOut, err, jsonMode)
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

const (
	commandGroupSessions  = "sessions"
	commandGroupWorkspace = "workspace"
	commandGroupSecurity  = "security"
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
		Long:          "work creates isolated container sessions with CoW-cloned private Git repositories, canonical container paths, copy-on-write dependency caching and snapshots, permission profiles, loopback port publishing, dual Docker and Apple container runtime support, and remote SSH host dispatch.",
		Version:       a.version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(_ *cobra.Command, _ []string) error {
			return validateClientProtocol(a.clientProtocol)
		},
	}
	root.SetOut(a.out)
	root.SetErr(a.errOut)
	root.PersistentFlags().StringVar(&a.configPath, "config", "", "config file path (overrides WORK_CONFIG; default $XDG_CONFIG_HOME/work/config.toml or ~/.config/work/config.toml)")
	root.PersistentFlags().StringVar(&a.host, "host", "", "run command on a remote SSH host or configured host alias")
	root.PersistentFlags().BoolVarP(&a.verbose, "verbose", "v", false, "print diagnostics to stderr")
	root.PersistentFlags().BoolVar(&a.debug, "debug", false, "print diagnostics plus extra debug details to stderr")
	root.PersistentFlags().IntVar(&a.clientProtocol, "client-protocol", 0, "remote client protocol version")
	_ = root.PersistentFlags().MarkHidden("client-protocol")

	root.AddGroup(
		&cobra.Group{ID: commandGroupSessions, Title: "Session Lifecycle:"},
		&cobra.Group{ID: commandGroupWorkspace, Title: "Workspace & Git:"},
		&cobra.Group{ID: commandGroupSecurity, Title: "Security & Trust:"},
		&cobra.Group{ID: commandGroupSetup, Title: "Setup & Diagnostics:"},
	)

	// Session Lifecycle
	addGroupedCommand(root, commandGroupSessions, a.newOnCommand())
	addGroupedCommand(root, commandGroupSessions, a.newForkCommand())
	addGroupedCommand(root, commandGroupSessions, a.newResumeCommand())
	addGroupedCommand(root, commandGroupSessions, a.newExecCommand())
	addGroupedCommand(root, commandGroupSessions, a.newKillCommand())
	addGroupedCommand(root, commandGroupSessions, a.newStopCommand())
	addGroupedCommand(root, commandGroupSessions, a.newListCommand())
	addGroupedCommand(root, commandGroupSessions, a.newStatusCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPathCommand())
	addGroupedCommand(root, commandGroupSessions, a.newEventsCommand())
	addGroupedCommand(root, commandGroupSessions, a.newRemoveCommand())
	addGroupedCommand(root, commandGroupSessions, a.newRestoreCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPurgeCommand())
	addGroupedCommand(root, commandGroupSessions, a.newPruneCommand())

	// Workspace & Git
	addGroupedCommand(root, commandGroupWorkspace, a.newAttachCommand())
	addGroupedCommand(root, commandGroupWorkspace, a.newDiffCommand())
	addGroupedCommand(root, commandGroupWorkspace, a.newFetchCommand())
	addGroupedCommand(root, commandGroupWorkspace, a.newSnapshotCommand())

	// Security & Trust
	addGroupedCommand(root, commandGroupSecurity, a.newTrustCommand())
	addGroupedCommand(root, commandGroupSecurity, a.newUntrustCommand())

	// Setup & Diagnostics
	addGroupedCommand(root, commandGroupSetup, a.newInitCommand())
	addGroupedCommand(root, commandGroupSetup, a.newImageCommand())
	addGroupedCommand(root, commandGroupSetup, a.newDoctorCommand())

	// Additional commands
	root.AddCommand(newCompletionCommand(root))
	root.AddCommand(a.newManCommand(root))

	a.wrapRemoteForwarding(root)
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
