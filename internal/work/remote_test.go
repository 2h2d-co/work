package work

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIsRemoteHost(t *testing.T) {
	if isRemoteHost("") || isRemoteHost("local") || isRemoteHost("LOCAL") {
		t.Fatal("empty or local should not be remote")
	}
	if !isRemoteHost("remote-box") {
		t.Fatal("remote-box should be remote")
	}
}

func TestValidateRemoteHostRejectsInjection(t *testing.T) {
	for _, bad := range []string{"", "-oProxyCommand=evil", "host with space", "host\nnewline", "host\x00nul"} {
		if _, err := validateRemoteHost(bad); err == nil {
			t.Fatalf("expected error for invalid host %q", bad)
		}
	}
	got, err := validateRemoteHost("remote-box")
	if err != nil || got != "remote-box" {
		t.Fatalf("validateRemoteHost(remote-box) = %q, %v", got, err)
	}
}

func TestBuildSSHCommandArgs(t *testing.T) {
	controlDir, err := ensureSSHControlDir()
	if err != nil {
		t.Fatal(err)
	}
	args, err := buildSSHCommandArgs("remote-box", true, []string{"on", "fix-foo", "--workspace", "/dev/2h2d-co", "--", "sh", "-c", "echo 'hi there'"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-o", "LogLevel=ERROR",
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60s",
		"-o", "ControlPath=" + filepath.Join(controlDir, "%C"),
		"-t",
		"--",
		"remote-box",
		`work 'on' 'fix-foo' '--workspace' '/dev/2h2d-co' '--' 'sh' '-c' 'echo '\''hi there'\'''`,
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildSSHCommandArgs(tty) =\n%#v\nwant\n%#v", args, want)
	}

	nonTTY, err := buildSSHCommandArgs("remote-box", false, []string{"list", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(nonTTY, "-t") {
		t.Fatalf("non-tty ssh args unexpectedly contained -t: %#v", nonTTY)
	}
	if !strings.Contains(nonTTY[len(nonTTY)-1], "work 'list' '--json'") {
		t.Fatalf("unexpected remote command: %#v", nonTTY)
	}
}
