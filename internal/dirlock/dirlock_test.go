// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

//go:build unix

package dirlock

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAcquire(t *testing.T) {
	dir := t.TempDir()
	release, err := Acquire(dir, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(dir, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), dir) {
		t.Errorf("a second holder: error = %v, want one that names the directory", err)
	}
	release()
	release, err = Acquire(dir, 0)
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	release()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the lock left %v (%v), want nothing", entries, err)
	}
}

func TestClassify(t *testing.T) {
	if err := classify(unix.EBADF); !errors.Is(err, ErrUnsupported) || !errors.Is(err, unix.EBADF) {
		t.Errorf("EBADF = %v, want it reported as unsupported", err)
	}
	if err := classify(unix.EIO); errors.Is(err, ErrUnsupported) {
		t.Errorf("EIO = %v, want a plain failure", err)
	}
}
