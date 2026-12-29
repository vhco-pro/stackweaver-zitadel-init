// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package export

import (
	"slices"
	"testing"
)

func TestNames(t *testing.T) {
	if len(GeneratedNames) != 9 {
		t.Errorf("GeneratedNames has %d names, want 9", len(GeneratedNames))
	}
	if !slices.Equal(LauncherNames, []string{"STACKWEAVER_HOSTED_SECRET"}) {
		t.Errorf("LauncherNames = %v, want the hosted secret only", LauncherNames)
	}
	for list, names := range map[string][]string{
		"GeneratedNames": GeneratedNames, "LauncherNames": LauncherNames, "SingleSignOnNames": SingleSignOnNames,
	} {
		seen := map[string]bool{}
		for _, name := range names {
			if seen[name] {
				t.Errorf("%s has %s twice", list, name)
			}
			seen[name] = true
			if !slices.Contains(GeneratedNames, name) {
				t.Errorf("%s has %s, which GeneratedNames does not", list, name)
			}
		}
	}
}
