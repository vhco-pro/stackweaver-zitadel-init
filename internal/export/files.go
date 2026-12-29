// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

// Package export copies the values the Compose services read from files out of the install
// directory into volumes of their own, and then removes group and other access from the files of
// that directory that hold secrets. It runs as root in a directory another account can write to,
// so every file is opened once, checked on the open handle, and read and changed through it.
package export

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// openPlain opens name, an entry of root's directory, and returns it only when it is a regular
// file with exactly one link. A missing file is fs.ErrNotExist.
//
// It calls openat itself, because os.Root follows a symbolic link that stays inside the root even
// when the caller passes O_NOFOLLOW. O_NONBLOCK keeps a FIFO from blocking the open.
func openPlain(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	if name != filepath.Base(name) {
		return nil, nil, fmt.Errorf("opening %s: not the name of a file in the install directory", name)
	}
	dir, err := root.Open(".")
	if err != nil {
		return nil, nil, fmt.Errorf("opening the install directory: %w", err)
	}
	defer func() { _ = dir.Close() }()

	fd, err := openat(dir, name)
	if errors.Is(err, unix.ELOOP) {
		return nil, nil, fmt.Errorf("opening %s: it is a symbolic link, which this step does not follow: %w", name, err)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("opening %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name) //nolint:gosec // openat returned a valid descriptor

	info, err := checkPlain(f, name)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func openat(dir *os.File, name string) (int, error) {
	for {
		fd, err := unix.Openat(int(dir.Fd()), name, //nolint:gosec // a descriptor fits an int
			unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func checkPlain(f *os.File, name string) (os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("reading the metadata of %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("reading the metadata of %s: no ownership information", name)
	}
	if st.Nlink != 1 {
		return nil, fmt.Errorf("%s has %d hard links; it must have one", name, st.Nlink)
	}
	return info, nil
}
