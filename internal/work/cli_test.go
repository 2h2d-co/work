package work

import (
	"bytes"
	"strings"
	"testing"
)

func TestRootCommandSurface(t *testing.T) {
	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	for _, name := range []string{"init", "on", "list", "resume", "path", "rm", "doctor", "completion", "man"} {
		if _, _, err := cmd.Find([]string{name}); err != nil {
			t.Fatalf("command %q not found: %v", name, err)
		}
	}
}

func TestRootHelpUsesInjectedOutput(t *testing.T) {
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd := newRootCommand("test", &out, &errOut)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "work [command]") {
		t.Fatalf("help output did not contain command usage: %q", out.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", errOut.String())
	}
}
