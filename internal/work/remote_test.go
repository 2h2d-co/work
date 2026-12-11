package work

import (
	"slices"
	"strings"
	"testing"
)

func TestIsRemoteHost(t *testing.T) {
	if isRemoteHost("") || isRemoteHost("local") || isRemoteHost("LOCAL") {
		t.Fatal("empty or local should not be remote")
	}
	if !isRemoteHost("eminent-cattle") {
		t.Fatal("eminent-cattle should be remote")
	}
}

func TestValidateRemoteHostRejectsInjection(t *testing.T) {
	for _, bad := range []string{"", "-oProxyCommand=evil", "host with space", "host\nnewline", "host\x00nul"} {
		if _, err := validateRemoteHost(bad); err == nil {
			t.Fatalf("expected error for invalid host %q", bad)
		}
	}
	got, err := validateRemoteHost("eminent-cattle")
	if err != nil || got != "eminent-cattle" {
		t.Fatalf("validateRemoteHost(eminent-cattle) = %q, %v", got, err)
	}
}

func TestBuildSSHCommandArgs(t *testing.T) {
	args, err := buildSSHCommandArgs("eminent-cattle", true, []string{"on", "fix-foo", "--workspace", "/dev/2h2d-co", "--", "sh", "-c", "echo 'hi there'"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-t",
		"--",
		"eminent-cattle",
		`work 'on' 'fix-foo' '--workspace' '/dev/2h2d-co' '--' 'sh' '-c' 'echo '\''hi there'\'''`,
	}
	if !slices.Equal(args, want) {
		t.Fatalf("buildSSHCommandArgs(tty) =\n%#v\nwant\n%#v", args, want)
	}

	nonTTY, err := buildSSHCommandArgs("eminent-cattle", false, []string{"list", "--json"})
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
