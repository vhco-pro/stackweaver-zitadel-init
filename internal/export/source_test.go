// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

//go:build unix

package export

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Which owners a copied file may have. Only root can create the cases, so this runs in a container,
// like TestRun_AsRoot.
func TestRun_AsRoot_SourceOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: gives files to other users")
	}
	const operator, stranger = 4321, 5432
	for _, tt := range []struct {
		name    string
		owner   int
		refused bool
	}{
		{keyFile, operator, false},
		{keyFile, 0, false}, // root put the key there
		{keyFile, stranger, true},
		{".env", operator, false},
		{".env", 0, false},
		{".env", stranger, true},
		{"sso.env", stranger, false}, // never copied: left alone with a warning
	} {
		for _, mode := range []os.FileMode{0o400, 0o644} {
			t.Run(fmt.Sprintf("%s of user %d at %o", tt.name, tt.owner, mode), func(t *testing.T) {
				in := newInstall(t)
				must(t, os.Chown(in.dir, operator, operator))
				for _, name := range secretFiles {
					must(t, os.Chown(filepath.Join(in.dir, name), operator, operator))
				}
				path := filepath.Join(in.dir, tt.name)
				must(t, os.Chmod(path, mode))
				must(t, os.Chown(path, tt.owner, tt.owner))

				if tt.refused {
					in.refused(t, tt.name, fmt.Sprintf("user %d", tt.owner))
					return
				}
				cfg := in.config()
				cfg.chown = nil
				must(t, Run(cfg))
				if got := read(t, filepath.Join(in.githubApp, keyFile)); got != "content of "+keyFile+"\n" {
					t.Errorf("the key's copy = %q", got)
				}
				if tt.owner != operator && mode == 0o644 && !strings.Contains(in.warnings.String(), tt.name) {
					t.Errorf("warnings = %q, want one that names %s", in.warnings.String(), tt.name)
				}
			})
		}
	}
}

// An external identity provider is configured when zitadel-init, which Compose gives .env and then
// sso.env, has a client ID in its environment. The values below are what `docker compose config`
// (v5.8.1) makes of each line.
func TestRun_SeesTheIdentityProviderAsComposeDoes(t *testing.T) {
	const id = "AZURE_AD_CLIENT_ID"
	for _, tt := range []struct {
		name, env, sso string
		configured     bool
	}{
		{"a value", "", id + "=an-id\n", true},
		{"empty", "", id + "=\n", false},
		{"empty in double quotes", "", id + "=\"\"\n", false},
		{"empty in quotes, then a comment", "", id + "='' # unused\n", false},
		{"a value in quotes", "", id + "=\"an-id\" # ours\n", true},
		{"spaces only", "", id + "=   \n", false},
		{"an empty later line", "", id + "=an-id\n" + id + "=\n", false},
		{"a later value", "", id + "=\n" + id + "=an-id\n", true},
		{"emptied in sso.env", id + "=an-id\n", id + "=\n", false},
		{"in .env only", id + "=an-id\n", "", true},
		{"commented out", "", "#" + id + "=an-id\n", false},
		{"with export", "", "export " + id + "=an-id\n", true},
		{"with a colon", "", id + ": an-id\n", true},
		// Compose takes a comment right after the equals sign for the value, and zitadel-init then
		// registers a provider with it, so the webhook keys are needed.
		{"a comment after an empty value", "", id + "= # unused\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstall(t)
			env := completeEnv()
			for _, name := range SingleSignOnNames {
				env[name] = ""
			}
			in.writeEnv(t, env)
			path := filepath.Join(in.dir, ".env")
			must(t, os.WriteFile(path, []byte(read(t, path)+tt.env), 0o600))
			writeFile(t, in.dir, "sso.env", tt.sso, 0o644)
			if tt.configured {
				in.refused(t, SingleSignOnNames[0])
				return
			}
			must(t, Run(in.config()))
		})
	}
}
