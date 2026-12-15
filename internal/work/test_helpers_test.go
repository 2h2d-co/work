package work

import (
	"os"
	"testing"
)

func assertPrivatePath(t *testing.T, path string, wantDir bool, wantMode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() != wantDir {
		t.Fatalf("%s IsDir() = %t, want %t", path, info.IsDir(), wantDir)
	}
	if got := info.Mode().Perm(); got != wantMode {
		t.Fatalf("%s mode = %04o, want %04o", path, got, wantMode)
	}
}

func materializeTestSessionWorkspace(
	t *testing.T,
	cfg *Config,
	projectCfg ProjectConfig,
	target workspaceTarget,
	opts sessionCreateOptions,
	image string,
) (sessionRecord, string) {
	t.Helper()
	session, _, sessionRoot, err := prepareSessionWorkspaceReservation(cfg, projectCfg, target, opts, runtimeDocker, image, "/bin/bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := populateSessionWorkspace(t.Context(), projectCfg, target, opts, &session, nil); err != nil {
		_ = removeSessionRootOnError(sessionRoot, err)
		t.Fatal(err)
	}
	return session, sessionRoot
}
