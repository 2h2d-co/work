// Package main contains the work command-line entry point.
package main

import (
	"os"

	"github.com/2h2d-co/work/internal/work"
)

var version = "dev"

func main() {
	os.Exit(work.Execute(version, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
