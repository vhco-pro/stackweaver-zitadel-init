// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package main

import (
	"errors"
	"io/fs"
	"slices"
	"syscall"
	"testing"
	"time"
)

// ownedDir is a directory's file info with an owner, as os.Stat reports it on Linux.
type ownedDir struct{ uid, gid uint32 }

func (o ownedDir) Name() string       { return "deploy" }
func (o ownedDir) Size() int64        { return 0 }
func (o ownedDir) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (o ownedDir) ModTime() time.Time { return time.Time{} }
func (o ownedDir) IsDir() bool        { return true }
func (o ownedDir) Sys() any           { return &syscall.Stat_t{Uid: o.uid, Gid: o.gid} }

// fakeProcess records the credential calls a run makes, in order, starting as euid.
type fakeProcess struct {
	euid  int
	calls []string
	fail  string // the call that returns an error
	dirs  map[string]ownedDir
	// ignoreSetuid leaves the user unchanged on a setuid that reports success.
	ignoreSetuid bool
}

func (p *fakeProcess) identity() identity {
	call := func(name string) error {
		p.calls = append(p.calls, name)
		if p.fail == name {
			return syscall.EPERM
		}
		return nil
	}
	return identity{
		geteuid:   func() int { return p.euid },
		setgroups: func([]int) error { return call("setgroups") },
		setgid:    func(int) error { return call("setgid") },
		setuid: func(uid int) error {
			if err := call("setuid"); err != nil {
				return err
			}
			if !p.ignoreSetuid {
				p.euid = uid
			}
			return nil
		},
		stat: func(path string) (fs.FileInfo, error) {
			p.calls = append(p.calls, "stat "+path)
			if d, ok := p.dirs[path]; ok {
				return d, nil
			}
			return nil, fs.ErrNotExist
		},
	}
}

func TestDropToEnvDirOwnerSwitchesRootToTheDirectoryOwner(t *testing.T) {
	for _, owner := range []uint32{1000, 1001, 65532} {
		p := &fakeProcess{euid: 0, dirs: map[string]ownedDir{"/config/deploy": {uid: owner, gid: owner + 1}}}
		uid, err := dropToEnvDirOwner("/config/deploy/.env", p.identity())
		if err != nil {
			t.Fatalf("owner %d: %v", owner, err)
		}
		if uid != int(owner) || p.euid != int(owner) {
			t.Fatalf("owner %d: returned %d, running as %d", owner, uid, p.euid)
		}
		// The only file access is a stat of the directory, before any credential change, and the
		// groups change while the process can still change them.
		want := []string{"stat /config/deploy", "setgroups", "setgid", "setuid"}
		if !slices.Equal(p.calls, want) {
			t.Fatalf("owner %d: calls %v, want %v", owner, p.calls, want)
		}
	}
}

func TestDropToEnvDirOwnerStaysRootForARootOwnedDirectory(t *testing.T) {
	p := &fakeProcess{euid: 0, dirs: map[string]ownedDir{"/config/deploy": {uid: 0, gid: 0}}}
	uid, err := dropToEnvDirOwner("/config/deploy/.env", p.identity())
	if err != nil || uid != 0 {
		t.Fatalf("got %d, %v; want 0, nil", uid, err)
	}
	if !slices.Equal(p.calls, []string{"stat /config/deploy"}) {
		t.Fatalf("calls %v, want only the stat", p.calls)
	}
}

func TestDropToEnvDirOwnerKeepsANonRootUser(t *testing.T) {
	p := &fakeProcess{euid: 1000, dirs: map[string]ownedDir{"/config/deploy": {uid: 1001, gid: 1001}}}
	uid, err := dropToEnvDirOwner("/config/deploy/.env", p.identity())
	if err != nil || uid != 1000 {
		t.Fatalf("got %d, %v; want 1000, nil", uid, err)
	}
	if len(p.calls) != 0 {
		t.Fatalf("a non-root run touched its identity or the filesystem: %v", p.calls)
	}
}

func TestDropToEnvDirOwnerUsesTheNearestExistingDirectory(t *testing.T) {
	p := &fakeProcess{euid: 0, dirs: map[string]ownedDir{"/swc-state": {uid: 1001, gid: 1001}}}
	uid, err := dropToEnvDirOwner("/swc-state/new/.env", p.identity())
	if err != nil || uid != 1001 {
		t.Fatalf("got %d, %v; want 1001, nil", uid, err)
	}
}

// A failure at any step fails the run, so it never goes on as root, or with root's groups, in a
// directory someone else owns.
func TestDropToEnvDirOwnerFailsClosed(t *testing.T) {
	for _, step := range []string{"setgroups", "setgid", "setuid"} {
		p := &fakeProcess{euid: 0, fail: step, dirs: map[string]ownedDir{"/config/deploy": {uid: 1001, gid: 1001}}}
		if _, err := dropToEnvDirOwner("/config/deploy/.env", p.identity()); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("%s failing: got %v, want an EPERM error", step, err)
		}
	}

	p := &fakeProcess{euid: 0, ignoreSetuid: true, dirs: map[string]ownedDir{"/config/deploy": {uid: 1001, gid: 1001}}}
	if _, err := dropToEnvDirOwner("/config/deploy/.env", p.identity()); err == nil {
		t.Fatal("a setuid that left the process root was accepted")
	}

	p = &fakeProcess{euid: 0}
	if _, err := dropToEnvDirOwner("/config/deploy/.env", p.identity()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no directory to read an owner from: got %v", err)
	}
}
