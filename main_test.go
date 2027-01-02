// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/export"
)

func TestComposeInitRejectsNativeTLS(t *testing.T) {
	if os.Getenv("TEST_COMPOSE_INIT_NATIVE_TLS") == "1" {
		main()
		return
	}
	//nolint:gosec // Re-execute this test binary with a fixed test selector.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestComposeInitRejectsNativeTLS$")
	cmd.Env = []string{
		"TEST_COMPOSE_INIT_NATIVE_TLS=1",
		"ZITADEL_INIT_MODE=api-urls",
		"ZITADEL_TLS_MODE=enabled",
		"ZITADEL_PAT_PATH=" + filepath.Join(t.TempDir(), "not-yet-provisioned"),
	}
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, want exit 1; output:\n%s", err, output)
	}
	if !strings.Contains(string(output), "ZITADEL_TLS_MODE=enabled is unsupported") ||
		!strings.Contains(string(output), "ZITADEL_TLS_MODE=external") {
		t.Fatalf("expected the TLS mode error before reading the admin PAT; output:\n%s", output)
	}
}

func TestAdminPATStartupRecoveryPreservesTheSecret(t *testing.T) {
	for _, tc := range []struct {
		name, message string
	}{
		{"rejected", rejectedAdminPATMessage},
		{"missing", missingAdminPATMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, destructive := range []string{"delete", "reinstall"} {
				if strings.Contains(tc.message, destructive) {
					t.Errorf("startup recovery recommends %q", destructive)
				}
			}
			for _, step := range []string{
				"Keep the Zitadel Secret and its master key",
				"IAM_OWNER machine user",
				"configured admin PAT key (admin-pat by default)",
				"set admin-pat-id to an empty string",
				"restart the Zitadel pod",
			} {
				if !strings.Contains(tc.message, step) {
					t.Errorf("startup recovery omits %q", step)
				}
			}
		})
	}
}

func TestExportSecretsCommand(t *testing.T) {
	for _, tt := range []struct {
		name       string
		env        map[string]string
		installDir string
	}{
		{"the default project root", nil, "/config/deploy"},
		{"a project root of its own", map[string]string{"PROJECT_ROOT": "/srv"}, "/srv/deploy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got export.Config
			var stdout, stderr bytes.Buffer
			handled, code := exportSecrets([]string{"/zitadel-init", "export-secrets"}, envMap(tt.env),
				func(cfg export.Config) error { got = cfg; return nil }, &stdout, &stderr)
			if !handled || code != 0 {
				t.Fatalf("handled = %v, exit code = %d; want the command to run and exit 0", handled, code)
			}
			if got.InstallDir != tt.installDir {
				t.Errorf("install directory = %s, want %s", got.InstallDir, tt.installDir)
			}
			if got.APIDir != "/run/stackweaver/api" || got.LauncherDir != "/run/stackweaver/launcher" || got.GitHubAppDir != "/run/stackweaver/github-app" {
				t.Errorf("output directories = %s, %s, %s", got.APIDir, got.LauncherDir, got.GitHubAppDir)
			}
			if got.Warnings != &stderr {
				t.Error("warnings do not go to standard error")
			}
		})
	}
}

func TestExportSecretsCommand_FailureExitsNonZero(t *testing.T) {
	var stdout, stderr bytes.Buffer
	handled, code := exportSecrets([]string{"/zitadel-init", "export-secrets"}, envMap(nil),
		func(export.Config) error { return errors.New("sso.env is not a regular file") }, &stdout, &stderr)
	if !handled || code == 0 {
		t.Fatalf("handled = %v, exit code = %d; want a non-zero exit", handled, code)
	}
	if !strings.Contains(stderr.String(), "sso.env is not a regular file") {
		t.Errorf("standard error = %q, want the reason", stderr.String())
	}
}

// Every other form is the provisioning run, as before.
func TestExportSecretsCommand_OtherArguments(t *testing.T) {
	for _, args := range [][]string{{"/zitadel-init"}, {"/zitadel-init", "other"}, {"/zitadel-init", "other", "export-secrets"}} {
		handled, _ := exportSecrets(args, envMap(nil), func(export.Config) error {
			t.Error("the export ran")
			return nil
		}, &bytes.Buffer{}, &bytes.Buffer{})
		if handled {
			t.Errorf("%v was handled as export-secrets", args)
		}
	}
}
