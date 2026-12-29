// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

package export

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// refusals are the ways a name can be something other than a plain file of the install directory.
// Each replaces dir/name and returns the path of the file it points at, or "" when there is none.
// outside is a directory beside the install directory.
var refusals = []struct {
	name  string
	place func(t *testing.T, dir, name, outside string) (target string)
}{
	{"a symbolic link to a file outside the directory", func(t *testing.T, dir, name, outside string) string {
		target := writeFile(t, outside, "target", "outside\n", 0o644)
		must(t, os.Symlink(target, filepath.Join(dir, name)))
		return target
	}},
	{"a symbolic link to a file inside the directory", func(t *testing.T, dir, name, _ string) string {
		target := writeFile(t, dir, "inside-target", "inside\n", 0o644)
		must(t, os.Symlink("inside-target", filepath.Join(dir, name)))
		return target
	}},
	{"a second hard link to a file", func(t *testing.T, dir, name, outside string) string {
		target := writeFile(t, outside, "target", "outside\n", 0o644)
		must(t, os.Link(target, filepath.Join(dir, name)))
		return target
	}},
	{"a directory", func(t *testing.T, dir, name, _ string) string {
		must(t, os.Mkdir(filepath.Join(dir, name), 0o755)) //nolint:gosec // the mode the case needs
		return ""
	}},
	{"a FIFO", func(t *testing.T, dir, name, _ string) string {
		must(t, syscall.Mkfifo(filepath.Join(dir, name), 0o644))
		return ""
	}},
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// writeFile writes dir/name with exactly mode, whatever the umask, and returns its path.
func writeFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	must(t, os.WriteFile(path, []byte(content), 0o600))
	must(t, os.Chmod(path, mode))
	return path
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	must(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestOpenPlain_RegularFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, ".env", "A=1\n", 0o644)

	f, info, err := openPlain(openRoot(t, dir), ".env")
	if err != nil {
		t.Fatalf("openPlain: %v", err)
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(f)
	must(t, err)
	if string(content) != "A=1\n" {
		t.Errorf("read %q through the handle", content)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %o, want 644", info.Mode().Perm())
	}
}

func TestOpenPlain_MissingFile(t *testing.T) {
	_, _, err := openPlain(openRoot(t, t.TempDir()), ".env")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestOpenPlain_Refuses(t *testing.T) {
	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.place(t, dir, "sso.env", t.TempDir())

			f, _, err := openPlain(openRoot(t, dir), "sso.env")
			if err == nil {
				_ = f.Close()
				t.Fatal("openPlain returned a handle, want an error")
			}
			if !strings.Contains(err.Error(), "sso.env") {
				t.Errorf("error %q does not name the file", err)
			}
			if errors.Is(err, fs.ErrNotExist) {
				t.Errorf("error %q reads as a missing file, which the caller skips", err)
			}
		})
	}
}

// A name is one entry of the directory; a path could lead out of it.
func TestOpenPlain_RefusesAPath(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "deploy")
	must(t, os.Mkdir(dir, 0o700))
	writeFile(t, parent, "outside", "x", 0o644)

	if f, _, err := openPlain(openRoot(t, dir), "../outside"); err == nil {
		_ = f.Close()
		t.Fatal("openPlain opened a file outside the directory")
	}
}
