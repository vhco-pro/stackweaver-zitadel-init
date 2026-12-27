// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

//go:build unix

package output

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/dirlock"
	"golang.org/x/sys/unix"
)

// holdDirLock takes the lock export-secrets holds on the install directory while it works.
func holdDirLock(t *testing.T, dir string) (release func()) {
	t.Helper()
	d, err := os.Open(dir) //nolint:gosec // a directory of this test
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // a descriptor fits an int
		t.Fatal(err)
	}
	return func() { _ = d.Close() }
}

// While export-secrets works on the directory, .env is neither read nor replaced: a writer that
// read before the lock would put back values, and a mode, that are no longer current.
func TestUpdateComposeEnv_WaitsForExportSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("A=old\n"), 0o644); err != nil { //nolint:gosec // the mode before the export
		t.Fatal(err)
	}
	release := holdDirLock(t, filepath.Dir(path))
	result := make(chan error, 1)
	go func() { result <- UpdateComposeEnv(path, [][2]string{{"B", "new"}}) }()
	select {
	case err := <-result:
		t.Fatalf("the writer ended (%v) while the lock was held", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := os.WriteFile(path, []byte("A=current\n"), 0o644); err != nil { //nolint:gosec // as above
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer did not continue after the lock was free")
	}
	if env := readEnv(t, path); env["A"] != "current" || env["B"] != "new" {
		t.Errorf("env = %v, want the value written meanwhile and the new one", env)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v (%v), want the owner-only one", fi.Mode().Perm(), err)
	}
}

// Two first runs must agree on the hosted secret: the second one finds the first one's.
func TestWriteComposeEnv_ReadsTheHostedSecretUnderTheLock(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "deploy", ".env")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	release := holdDirLock(t, filepath.Dir(path))
	result := make(chan error, 1)
	go func() { result <- WriteComposeEnv(path, root, "api", "s", "t", "u", "", "", BFFClient{}) }()
	time.Sleep(150 * time.Millisecond)
	if err := os.WriteFile(path, []byte("STACKWEAVER_HOSTED_SECRET=first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	env := readEnv(t, path)
	if got := env["STACKWEAVER_HOSTED_SECRET"]; got != "first" || env["ZITADEL_API_CLIENT_ID"] != "api" {
		t.Errorf("hosted secret = %q, client ID = %q; want the secret the other run stored and this run's ID", got, env["ZITADEL_API_CLIENT_ID"])
	}
}

// A file system without locks keeps working as before: a secret Zitadel returns once is stored.
func TestUpdateComposeEnv_WithoutLockSupport(t *testing.T) {
	orig := lockDir
	lockDir = func(string, time.Duration) (func(), error) { return nil, dirlock.ErrUnsupported }
	defer func() { lockDir = orig }()
	path := filepath.Join(t.TempDir(), "deploy", ".env")
	if err := UpdateComposeEnv(path, [][2]string{{"A", "1"}}); err != nil {
		t.Fatal(err)
	}
	if got := readEnv(t, path)["A"]; got != "1" {
		t.Errorf("A = %q, want the value stored", got)
	}
}
