// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

//go:build unix

package export

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func statOf(t *testing.T, path string) (mode os.FileMode, uid, gid uint32) {
	t.Helper()
	info, err := os.Lstat(path)
	must(t, err)
	st := info.Sys().(*syscall.Stat_t)
	return info.Mode().Perm(), st.Uid, st.Gid
}

func TestTighten(t *testing.T) {
	tests := []struct{ before, after os.FileMode }{
		{0o644, 0o600},
		{0o640, 0o600},
		{0o444, 0o400},
		{0o400, 0o400},
		{0o600, 0o600},
	}
	for _, tt := range tests {
		t.Run(tt.before.String(), func(t *testing.T) {
			dir := t.TempDir()
			path := writeFile(t, dir, "vcs.env", "A=1\n", tt.before)
			_, uid, gid := statOf(t, path)
			f, info, err := openPlain(openRoot(t, dir), "vcs.env")
			must(t, err)
			defer func() { _ = f.Close() }()

			changed, warning, err := tighten(f, info, uid)
			if err != nil || warning != "" {
				t.Fatalf("tighten: warning %q, error %v", warning, err)
			}
			if want := tt.before != tt.after; changed != want {
				t.Errorf("changed = %v, want %v", changed, want)
			}
			mode, uidAfter, gidAfter := statOf(t, path)
			if mode != tt.after {
				t.Errorf("mode = %o, want %o", mode, tt.after)
			}
			if uidAfter != uid || gidAfter != gid {
				t.Errorf("owner = %d:%d, want %d:%d", uidAfter, gidAfter, uid, gid)
			}
		})
	}
}

// After tightening a file of another account, the account that runs Compose could not read it.
func TestTighten_LeavesAnotherOwnersFile(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "vcs.env", "A=1\n", 0o644)
	_, uid, _ := statOf(t, path)
	f, info, err := openPlain(openRoot(t, dir), "vcs.env")
	must(t, err)
	defer func() { _ = f.Close() }()

	changed, warning, err := tighten(f, info, uid+1)
	if err != nil || changed {
		t.Fatalf("changed = %v, error = %v; want the file left alone", changed, err)
	}
	if !strings.Contains(warning, "vcs.env") {
		t.Errorf("warning %q does not name the file", warning)
	}
	if mode, _, _ := statOf(t, path); mode != 0o644 {
		t.Errorf("mode = %o, want 644", mode)
	}
}

// The mode change goes to the file that was checked, also when its name has since been given away.
func TestTighten_ChangesTheCheckedFile(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "vcs.env", "A=1\n", 0o644)
	_, uid, _ := statOf(t, path)
	f, info, err := openPlain(openRoot(t, dir), "vcs.env")
	must(t, err)
	defer func() { _ = f.Close() }()
	moved := filepath.Join(dir, "moved")
	must(t, os.Rename(path, moved))
	target := writeFile(t, t.TempDir(), "target", "x", 0o644)
	must(t, os.Symlink(target, path))

	if _, _, err := tighten(f, info, uid); err != nil {
		t.Fatal(err)
	}
	if mode, _, _ := statOf(t, moved); mode != 0o600 {
		t.Errorf("the checked file's mode = %o, want 600", mode)
	}
	if mode, _, _ := statOf(t, target); mode != 0o644 {
		t.Errorf("the link target's mode = %o, want 644", mode)
	}
}
