// Package main contains the work command-line entry point.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/2h2d-co/work/internal/work"
)

var version = "dev"

func main() {
	cmd := work.NewRootCommand(version)
	if err := cmd.Execute(); err != nil {
		var exitErr work.ExitError
		code := 1
		if errors.As(err, &exitErr) {
			code = exitErr.Code
		}
		fmt.Fprintln(os.Stderr, "Error:", err.Error())
		os.Exit(code)
	}
}
