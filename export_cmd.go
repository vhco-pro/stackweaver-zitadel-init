// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/export"
)

// exportSecrets runs the export-secrets command when args name it: the Compose step that gives the
// API, the orchestrator and the launcher their own copies of what they read from files, and makes
// the originals readable by their owner only. It stays root, because it gives files to other users.
// It reports whether args named the command, and the exit code.
func exportSecrets(args []string, getenv func(string) string, run func(export.Config) error, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) < 2 || args[1] != "export-secrets" {
		return false, 0
	}
	projectRoot := getenv("PROJECT_ROOT")
	if projectRoot == "" {
		projectRoot = "/config"
	}
	err := run(export.Config{
		InstallDir:   filepath.Join(projectRoot, "deploy"),
		APIDir:       "/run/stackweaver/api",
		LauncherDir:  "/run/stackweaver/launcher",
		GitHubAppDir: "/run/stackweaver/github-app",
		Warnings:     stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "export-secrets: %v\n", err)
		return true, 1
	}
	_, _ = fmt.Fprintln(stdout, "The services' copies of the generated values are up to date, and the files that hold secrets have no group or other access, except those named in a warning.")
	return true, 0
}
