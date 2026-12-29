// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"slices"
	"testing"
)

// A fresh Compose install cannot save a URL on the api host: Zitadel resolves the host when the
// URL is saved, and the api container starts only after zitadel-init. The first run therefore
// creates everything without those URLs, and the api-urls run, once the API is healthy, adds them.

// The first run creates the BFF app without the back-channel URI; the api-urls run adds it and
// keeps every redirect, and a second api-urls run is a no-op.
func TestEnsureBFFBackChannelLogout_AddsTheURIOnceToAnAppCreatedWithout(t *testing.T) {
	f := newFakeApps()
	c := clientWithApps(f)
	if _, _, err := c.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, ""); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got := f.created.GetBackChannelLogoutUri(); got != "" {
		t.Fatalf("the first run set back-channel URI %q", got)
	}

	if err := c.EnsureBFFBackChannelLogout("proj", bffBackChan); err != nil {
		t.Fatalf("api-urls run: %v", err)
	}
	cfg := f.apps[bffAppName].GetOidcConfiguration()
	if cfg.GetBackChannelLogoutUri() != bffBackChan {
		t.Fatalf("back-channel URI = %q, want %q", cfg.GetBackChannelLogoutUri(), bffBackChan)
	}
	if !slices.Equal(cfg.GetRedirectUris(), bffRedirect) || !slices.Equal(cfg.GetPostLogoutRedirectUris(), bffPostLogout) {
		t.Fatalf("redirect URIs changed: %v / %v", cfg.GetRedirectUris(), cfg.GetPostLogoutRedirectUris())
	}

	before := f.updates
	if err := c.EnsureBFFBackChannelLogout("proj", bffBackChan); err != nil {
		t.Fatalf("second api-urls run: %v", err)
	}
	if f.updates != before {
		t.Fatalf("a second api-urls run updated the app again (%d -> %d updates)", before, f.updates)
	}
}

// The api-urls run reconciles an app zitadel-init made; it never creates one.
func TestEnsureBFFBackChannelLogout_RefusesAMissingApp(t *testing.T) {
	f := newFakeApps()
	if err := clientWithApps(f).EnsureBFFBackChannelLogout("proj", bffBackChan); err == nil {
		t.Fatal("want an error when the BFF app does not exist")
	}
	if f.created != nil {
		t.Fatal("the api-urls run created an app")
	}
}
