// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"errors"
	"strings"
	"testing"
)

// A failed restart leaves an API without its recovered webhook key, so the run has not recovered
// it. Without a recovery the API keeps working on what it has.
func TestRestartResult(t *testing.T) {
	failure := errors.New("no restart")
	if err := restartResult(true, failure); !errors.Is(err, failure) || !strings.Contains(err.Error(), "webhook") {
		t.Errorf("after a recovery: error = %v, want one about the webhook key", err)
	}
	if err := restartResult(false, failure); err != nil {
		t.Errorf("without a recovery: error = %v, want none", err)
	}
	if err := restartResult(true, nil); err != nil {
		t.Errorf("after a restart: error = %v, want none", err)
	}
}
