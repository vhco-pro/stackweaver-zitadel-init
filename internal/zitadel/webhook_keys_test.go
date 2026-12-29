// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	actionV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/action/v2"
)

func existingTargets(base string) *fakeActions {
	return &fakeActions{targets: []*actionV2.Target{
		{Id: "t1", Name: idpSyncTargetName, Endpoint: base + idpSyncPath},
		{Id: "t2", Name: complementTokenTargetName, Endpoint: base + complementTokenPath},
	}}
}

// captureStdout returns what run prints.
func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	run()
	_ = w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const advice = "recreate the API like this"

// An install that lost its copy of a key gets the one Zitadel still signs with. Nothing is renewed,
// so an API that holds the key keeps working and a second run gets the same one.
func TestConfigureActions_ReadsAMissingSigningKeyBack(t *testing.T) {
	for _, tt := range []struct {
		name           string
		idp, token     bool
		idpKey, tokKey string
	}{
		{"none missing", false, false, "", ""},
		{"the IdP sync key", true, false, "current-t1", ""},
		{"the complement token key", false, true, "", "current-t2"},
		{"both", true, true, "current-t1", "current-t2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
			f := existingTargets(apiBase)
			for _, target := range f.targets {
				target.SigningKey = "current-" + target.GetId()
			}
			for run := range 2 {
				var keys WebhookKeys
				var err error
				out := captureStdout(t, func() {
					keys, err = actionsClient(f).ConfigureActions(ActionsOptions{
						BaseURL: apiBase, IDPSyncKeyMissing: tt.idp, ComplementTokenKeyMissing: tt.token, APIAdvice: advice,
					})
				})
				if err != nil {
					t.Fatal(err)
				}
				if want := (WebhookKeys{IDPSync: tt.idpKey, ComplementToken: tt.tokKey, Recovered: tt.idp || tt.token}); keys != want {
					t.Errorf("run %d: keys = %+v, want %+v", run, keys, want)
				}
				if len(f.updates) != 0 {
					t.Errorf("run %d: updates = %v, want none", run, f.updates)
				}
				if strings.Contains(out, "current-") {
					t.Errorf("the log holds a key:\n%s", out)
				}
				if got := strings.Contains(out, advice); got != keys.Recovered {
					t.Errorf("the log gives the advice about the API: %v, want %v:\n%s", got, keys.Recovered, out)
				}
			}
		})
	}
}

// Moving a target to another address keeps its key, so the one read before the move is right.
func TestConfigureActions_MovesATargetAndReadsItsKeyBack(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets("http://localhost:8022")
	f.targets[0].SigningKey = "current-t1"
	keys, err := actionsClient(f).ConfigureActions(ActionsOptions{BaseURL: apiBase, IDPSyncKeyMissing: true})
	if err != nil || keys.IDPSync != "current-t1" {
		t.Fatalf("keys = %+v, error = %v; want the current key", keys, err)
	}
	if len(f.updates) != 2 || f.updates[0].GetEndpoint() != apiBase+idpSyncPath || f.updates[0].ExpirationSigningKey != nil {
		t.Errorf("updates = %v; want both targets moved and no key renewed", f.updates)
	}
}

// Only when Zitadel has no key to return is a new one made, and only for that target.
func TestConfigureActions_RenewsAKeyZitadelDoesNotReturn(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets(apiBase)
	f.targets[1].SigningKey = "current-t2"
	var keys WebhookKeys
	var err error
	out := captureStdout(t, func() {
		keys, err = actionsClient(f).ConfigureActions(ActionsOptions{
			BaseURL: apiBase, IDPSyncKeyMissing: true, ComplementTokenKeyMissing: true, APIAdvice: advice,
		})
	})
	if want := (WebhookKeys{IDPSync: "renewed-t1", ComplementToken: "current-t2", Recovered: true}); err != nil || keys != want {
		t.Fatalf("keys = %+v, error = %v; want %+v", keys, err, want)
	}
	if len(f.updates) != 1 {
		t.Fatalf("updates = %v, want one", f.updates)
	}
	if u := f.updates[0]; u.GetId() != "t1" || u.ExpirationSigningKey == nil || u.GetExpirationSigningKey().AsDuration() != 0 || u.Endpoint != nil {
		t.Errorf("update = %v, want only an immediate new key for t1", u)
	}
	if !strings.Contains(out, "new signing key") || strings.Contains(out, "renewed-") {
		t.Errorf("the log must speak of a new key and not hold it:\n%s", out)
	}
}

// A run that fails after the renewal stores nothing. The advice is out by then, and the next run
// reads the new key back.
func TestConfigureActions_AFailureAfterARenewal(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets(apiBase)
	f.executionErr = errors.New("no execution")
	opts := ActionsOptions{BaseURL: apiBase, IDPSyncKeyMissing: true, APIAdvice: advice}
	var err error
	out := captureStdout(t, func() { _, err = actionsClient(f).ConfigureActions(opts) })
	if !errors.Is(err, f.executionErr) || !strings.Contains(out, advice) {
		t.Fatalf("error = %v, log:\n%s\nwant the execution's error and the advice", err, out)
	}
	f.executionErr = nil
	keys, err := actionsClient(f).ConfigureActions(opts)
	if err != nil || keys.IDPSync != "renewed-t1" || !keys.Recovered || len(f.updates) != 1 {
		t.Errorf("keys = %+v, error = %v, updates = %v; want the renewed key read back", keys, err, f.updates)
	}
}

// On a stack whose api host does not resolve yet, the key is renewed and the address left alone.
func TestConfigureActions_RenewsWhileTheAPIIsPending(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets(apiBase)
	keys, err := actionsClient(f).ConfigureActions(ActionsOptions{BaseURL: apiBase, PendingBase: pendingBase, IDPSyncKeyMissing: true})
	if err != nil || keys.IDPSync != "renewed-t1" {
		t.Fatalf("keys = %+v, error = %v; want a new key", keys, err)
	}
	for _, e := range endpoints(f) {
		if !strings.HasPrefix(e, apiBase+"/") {
			t.Errorf("a target was moved to %s", e)
		}
	}
}

// One request both moves a target and renews its key, so there is no state in between.
func TestConfigureActions_MovesAndRenewsInOneUpdate(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets("http://localhost:8022")
	keys, err := actionsClient(f).ConfigureActions(ActionsOptions{BaseURL: apiBase, IDPSyncKeyMissing: true})
	if err != nil || keys.IDPSync != "renewed-t1" {
		t.Fatalf("keys = %+v, error = %v; want a new key", keys, err)
	}
	if len(f.updates) != 2 || f.updates[0].GetEndpoint() != apiBase+idpSyncPath || f.updates[1].ExpirationSigningKey != nil {
		t.Errorf("updates = %v; want the first target moved with a new key and the second only moved", f.updates)
	}
}

// The keys of targets this run created are no recovery: no API can hold an older one.
func TestConfigureActions_ACreatedTargetIsNoRecovery(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	keys, err := actionsClient(&fakeActions{}).ConfigureActions(ActionsOptions{BaseURL: apiBase, IDPSyncKeyMissing: true, ComplementTokenKeyMissing: true})
	if err != nil || keys.IDPSync == "" || keys.ComplementToken == "" || keys.Recovered {
		t.Errorf("keys = %+v, error = %v; want two keys and no recovery", keys, err)
	}
}

// Without a key the install would go on as before and say it was repaired.
func TestConfigureActions_RefusesARenewalWithoutAKey(t *testing.T) {
	t.Setenv("AZURE_AD_CLIENT_ID", "azure-app")
	f := existingTargets(apiBase)
	f.withholdKey = true
	_, err := actionsClient(f).ConfigureActions(ActionsOptions{BaseURL: apiBase, IDPSyncKeyMissing: true})
	if err == nil || !strings.Contains(err.Error(), idpSyncTargetName) {
		t.Fatalf("error = %v, want one that names the target", err)
	}
}
