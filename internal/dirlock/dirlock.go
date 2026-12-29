// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

// Package dirlock keeps two runs of this program out of one directory at the same time, also when
// they are in different containers that mount it. It locks the directory itself, so it leaves no
// file behind. The lock ends with the process that holds it.
package dirlock

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// DefaultWait is how long a run waits for another one, which holds the lock for well under a second.
const DefaultWait = 30 * time.Second

// ErrUnsupported reports a file system that cannot lock a directory, as some network and shared
// file systems cannot.
var ErrUnsupported = errors.New("the file system cannot lock a directory")

// Acquire locks dir, which must exist, and waits at most wait for another holder.
func Acquire(dir string, wait time.Duration) (release func(), err error) {
	d, err := os.Open(dir) //nolint:gosec // a directory the caller works in
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", dir, err)
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		err := unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if err == nil {
			return func() { _ = d.Close() }, nil
		}
		busy := errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR)
		if busy && time.Now().Before(deadline) {
			continue
		}
		_ = d.Close()
		if busy {
			return nil, fmt.Errorf("another run still holds %s after %s; run this again when that one has ended", dir, wait)
		}
		return nil, fmt.Errorf("locking %s: %w", dir, classify(err))
	}
}

// classify adds ErrUnsupported to the errors of a file system without this lock. EBADF is among
// them: NFS wants a descriptor open for writing, which a directory never has.
func classify(err error) error {
	unsupported := []error{unix.EBADF, unix.EINVAL, unix.ENOLCK, unix.ENOSYS, unix.ENOTSUP, unix.EOPNOTSUPP}
	if slices.ContainsFunc(unsupported, func(e error) bool { return errors.Is(err, e) }) {
		return fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return err
}
