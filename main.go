// Package main contains the work command-line entry point.
package main

import (
	"os"

	"github.com/2h2d-co/work/internal/work"
)

var version = "dev"

func main() {
	cmd := work.NewRootCommand(version)
	executed, err := cmd.ExecuteC()
	if err != nil {
		if !work.IsAlreadyReportedError(err) {
			jsonMode := work.CommandRequestedJSON(executed, os.Args[1:])
			if !jsonMode && work.CommandRequestedProgressJSON(executed, os.Args[1:]) {
				work.WriteProgressTerminalError(os.Stderr, err)
			} else {
				work.WriteCLIError(os.Stderr, err, jsonMode)
			}
		}
		os.Exit(work.ExitCodeForError(err))
	}
}
