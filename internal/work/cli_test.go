package work

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestRootCommandSurface(t *testing.T) {
	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	for _, name := range []string{"init", "on", "attach", "resume", "stop", "exec", "list", "status", "diff", "path", "rm", "prune", "image", "doctor", "completion", "man"} {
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

func TestEmbeddedContainerfileMatchesDocsCopy(t *testing.T) {
	const docsPath = "../../docs/images/debian13-mise.Containerfile"
	docsData, err := os.ReadFile(docsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(embeddedDefaultContainerfile, docsData) {
		t.Fatalf("embedded debian13-mise.Containerfile drifted from %s", docsPath)
	}
}
