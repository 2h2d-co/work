package work

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func (a *App) newOnCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "on NAME",
		Short: "Create and enter a new isolated work session",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if err := requireAppleSilicon(); err != nil {
				return err
			}
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			a.verbosef("session name: %s", args[0])
			a.verbosef("base image: %s", cfg.Container.BaseImage)
			a.verbosef("shell: %s", cfg.Container.Shell)
			session, err := createRepositorySession(context.Background(), cfg, args[0])
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Created session %s\n", session.ID)
			_, _ = fmt.Fprintf(a.out, "Repository: %s\n", session.RepoPath)
			_, _ = fmt.Fprintf(a.out, "Container project path: %s\n", session.ContainerProjectPath)
			_, _ = fmt.Fprintln(a.out, "Container launch is not implemented yet.")
			return nil
		},
	}
}

func (a *App) newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List work sessions",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()
			sessions, err := store.listSessions(context.Background())
			if err != nil {
				return err
			}
			if len(sessions) == 0 {
				return nil
			}
			writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(writer, "ID\tNAME\tSTATUS\tBRANCH\tIMAGE\tREPO")
			for _, session := range sessions {
				_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\n", session.ID, session.Name, session.Status, session.Branch, session.Image, session.RepoPath)
			}
			return writer.Flush()
		},
	}
}

func (a *App) newResumeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "resume SESSION",
		Short: "Resume an existing work session",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if _, err := a.loadConfig(); err != nil {
				return err
			}
			return fmt.Errorf("work resume %s is not implemented yet", args[0])
		},
	}
}

func (a *App) newPathCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "path SESSION",
		Short: "Print a work session path",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()
			session, err := store.getSession(context.Background(), args[0])
			if err != nil {
				if errors.Is(err, errSessionNotFound) {
					return fmt.Errorf("session %q not found", args[0])
				}
				return err
			}
			_, _ = fmt.Fprintln(a.out, session.RepoPath)
			return nil
		},
	}
}

func (a *App) openConfiguredStateStore(cfg *Config) (*stateStore, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	return openStateStore(stateRoot)
}

func (a *App) newRemoveCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm SESSION",
		Aliases: []string{"remove"},
		Short:   "Remove a work session",
		Args:    cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if _, err := a.loadConfig(); err != nil {
				return err
			}
			return fmt.Errorf("work rm %s is not implemented yet", args[0])
		},
	}
}
