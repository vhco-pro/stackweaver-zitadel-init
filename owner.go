// Copyright (c) 2025 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// identity is the process credentials dropToEnvDirOwner reads and changes. The real one wraps the
// syscall package; tests substitute a fake, because only root can change its user.
type identity struct {
	geteuid   func() int
	setgroups func([]int) error
	setgid    func(int) error
	setuid    func(int) error
	stat      func(string) (fs.FileInfo, error)
}

var processIdentity = identity{
	geteuid:   os.Geteuid,
	setgroups: syscall.Setgroups,
	setgid:    syscall.Setgid,
	setuid:    syscall.Setuid,
	stat:      os.Stat,
}

// dropToEnvDirOwner makes a Compose run that started as root continue as the user that owns the
// directory holding its env file, so the files it writes there belong to whoever owns that
// directory: the operator's account, a service account or root. Compose starts zitadel-init as
// root because it cannot know that owner, and a fixed uid fails to write into a directory any
// other user owns. It returns the uid the run continues as.
//
// It runs before the process opens any file. A process that does not start as root keeps its
// user. Any failure to change the user is returned, and the caller exits: a run must never
// continue as root when the directory belongs to someone else.
func dropToEnvDirOwner(envPath string, id identity) (int, error) {
	euid := id.geteuid()
	if euid != 0 {
		return euid, nil
	}
	dir, fi, err := nearestExisting(filepath.Dir(envPath), id.stat)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("reading the owner of %s: no ownership information", dir)
	}
	uid, gid := int(st.Uid), int(st.Gid)
	if uid == 0 {
		return 0, nil
	}
	// The group list and group go first: once the user is no longer root, it cannot change them.
	if err := id.setgroups([]int{}); err != nil {
		return 0, fmt.Errorf("clearing supplementary groups: %w", err)
	}
	if err := id.setgid(gid); err != nil {
		return 0, fmt.Errorf("switching to group %d, the group of %s: %w", gid, dir, err)
	}
	if err := id.setuid(uid); err != nil {
		return 0, fmt.Errorf("switching to user %d, the owner of %s: %w", uid, dir, err)
	}
	if got := id.geteuid(); got != uid {
		return 0, fmt.Errorf("switching to user %d, the owner of %s: still running as user %d", uid, dir, got)
	}
	return uid, nil
}

// nearestExisting returns dir, or its closest ancestor that exists, with its file info. The env
// file's writer creates missing directories, which then belong to the user this run became.
func nearestExisting(dir string, stat func(string) (fs.FileInfo, error)) (string, fs.FileInfo, error) {
	for {
		fi, err := stat(dir)
		if err == nil {
			return dir, fi, nil
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, fs.ErrNotExist) || parent == dir {
			return "", nil, fmt.Errorf("reading the owner of %s: %w", dir, err)
		}
		dir = parent
	}
}
