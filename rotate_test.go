// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/k8s"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/output"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/zitadel"
)

func TestRotationRetriesAtTheNextIdleCheck(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	r := tokenRotator{now: func() time.Time { return now }}
	var lastSuccess time.Time
	calls := 0
	check := func() error {
		calls++
		if calls == 1 {
			return errors.New("admin PAT is not ready")
		}
		return nil
	}

	if err := r.checkRotation(&lastSuccess, check); err == nil {
		t.Fatal("the initial check should report the authentication error")
	}
	now = now.Add(handoffInterval)
	if err := r.checkRotation(&lastSuccess, check); err != nil || calls != 2 {
		t.Fatalf("idle check called rotation %d times, err = %v; want a second attempt", calls, err)
	}
	now = now.Add(handoffInterval)
	if err := r.checkRotation(&lastSuccess, check); err != nil || calls != 2 {
		t.Fatalf("idle check after success called rotation %d times, err = %v", calls, err)
	}
}

type firstBootClient struct {
	rotation.Tokens
}

func (firstBootClient) MyUserID(context.Context) (string, error) {
	return "", errors.New("admin PAT is not ready")
}

type firstBootStore struct {
	data map[string]string
}

func (s firstBootStore) Read() (map[string]string, string, error) { return s.data, "1", nil }

func (s firstBootStore) WriteIfUnchanged(_ string, data map[string]string) (bool, error) {
	for k, v := range data {
		s.data[k] = v
	}
	return false, nil
}

func TestStoreFirstBootPATKeepsTheExchangePending(t *testing.T) {
	t.Setenv("K8S_POD_NAME", "")
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	for _, tc := range []struct {
		name, initial, id, stale, wantToken, wantID, wantPending string
	}{
		{"fallback", "stale", "stale-id", "stale", "bootstrap", "", rotation.BootstrapPending},
		{"another run stored a token", "replacement", "id", "stale", "replacement", "id", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]string{"admin-pat": tc.initial, "admin-pat-id": tc.id}
			r := tokenRotator{store: firstBootStore{data: data}, now: time.Now}
			if err := r.storeFirstBootPAT(firstBootClient{}, "bootstrap", tc.stale); err != nil {
				t.Fatal(err)
			}
			if data["admin-pat"] != tc.wantToken || data["admin-pat-id"] != tc.wantID || data[rotation.BootstrapIDKey] != tc.wantPending {
				t.Fatal("fallback stored the wrong admin PAT, ID or pending marker")
			}
		})
	}
}

type rotationTestClient struct {
	rotationClient
	list          func(context.Context, string) ([]rotation.PAT, error)
	add           func(string) (string, string, error)
	remove        func(string, string) error
	closed        bool
	authenticated bool
	waitForAuth   bool
}

func TestSidecarReconcilesApplicationsBetweenTokenChecks(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "stackweaver")
	t.Setenv("K8S_API_DEPLOYMENT", "stackweaver-api")
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN", "login-service-user-token")
	t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN_ID", "login-service-user-token-id")
	t.Setenv("K8S_KEY_CLIENT_ID", "client-id")
	t.Setenv("K8S_KEY_CLIENT_SECRET", "client-secret")
	t.Setenv("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
	t.Setenv("K8S_KEY_BFF_CLIENT_SECRET", "bff-client-secret")
	t.Setenv("FRONTEND_REDIRECT_URI", "https://stackweaver.example/auth/callback")
	t.Setenv("FRONTEND_POST_LOGOUT_URI", "https://stackweaver.example")
	root := t.TempDir()
	initConfig := filepath.Join(root, "deploy", "zitadel-init.yaml")
	if err := os.Mkdir(filepath.Dir(initConfig), 0o700); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		data := map[string]string{
			"admin-pat": "admin-token", "admin-pat-id": "admin-id",
			output.LoginTokenKey(): "login-token", output.LoginTokenIDKey(): "login-id",
			"client-id": "api-id", "client-secret": "api-secret",
		}
		store := &appTestStore{firstBootStore: firstBootStore{data: data}, refuse: []int{2}}
		old := &rotationTestClient{}
		client := &appTestClient{rotationTestClient: &rotationTestClient{
			list: func(_ context.Context, user string) ([]rotation.PAT, error) {
				return []rotation.PAT{{ID: user + "-id", Expires: time.Now().Add(rotation.Lifetime)}}, nil
			},
		}, t: t}
		apps := appReconciler{projectRoot: root, projectID: "proj", store: store, writeSecret: store}
		type deploymentState struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
				} `json:"template"`
			} `json:"spec"`
		}
		var deployment deploymentState
		deployment.Metadata.ResourceVersion = "1"
		patches := 0
		kc := k8s.NewClientWithHTTP(&http.Client{Transport: deploymentTransport(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/apis/apps/v1/namespaces/stackweaver/deployments/stackweaver-api" {
				t.Errorf("unexpected Deployment request path %q", req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			switch req.Method {
			case http.MethodGet:
				if err := json.NewEncoder(w).Encode(deployment); err != nil {
					t.Error(err)
				}
			case http.MethodPatch:
				var patch deploymentState
				if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if patch.Metadata.ResourceVersion != deployment.Metadata.ResourceVersion {
					t.Error("Deployment patch did not use the version it read")
					w.WriteHeader(http.StatusConflict)
					return
				}
				deployment.Spec = patch.Spec
				patches++
				_, _ = io.WriteString(w, "{}")
			default:
				t.Errorf("unexpected Deployment request method %q", req.Method)
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		})}, "http://kubernetes.test", "test-token")
		r := tokenRotator{kc: kc, store: store, now: time.Now, newClient: func(token string) (rotationClient, error) {
			if token != "admin-token" {
				t.Fatal("opening the wrong admin client")
			}
			return client, nil
		}}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.rotateForever(ctx, old, "old-admin-token", apps.reconcile)
		synctest.Wait()
		if !old.closed || client.creations != 1 || data["bff-client-id"] != "" || client.deactivations != 0 || patches != 0 ||
			data[output.BFFIssueKey] != output.BFFIssuePending || data[output.RevisionKey()] != "" {
			t.Fatalf("first check must create the missing app and defer handoff after the rejected write. Creations = %d, deactivations = %d", client.creations, client.deactivations)
		}

		time.Sleep(handoffInterval)
		synctest.Wait()
		if client.checks != 2 || client.creations != 1 || data["bff-client-id"] != "bff-id" || data["bff-client-secret"] != "bff-secret" {
			t.Fatalf("the next check must save the original credentials without recreating the app. Checks = %d, creations = %d", client.checks, client.creations)
		}
		rev := data[output.RevisionKey()]
		if patches != 1 || rev == "" || deployment.Spec.Template.Metadata.Annotations[k8s.RevisionAnnotation] != rev {
			t.Fatalf("publishing BFF credentials must patch the Deployment once at revision %q, got %d patches", rev, patches)
		}
		if data[output.BFFIssueKey] != "" {
			t.Fatal("storing the BFF credentials must remove the marker")
		}
		if client.deactivations != 1 {
			t.Fatalf("publishing BFF credentials must retire the public app, got %d deactivations", client.deactivations)
		}
		if data["client-id"] != "api-id" || data["client-secret"] != "api-secret" || data[output.LoginTokenKey()] != "login-token" {
			t.Fatal("app reconciliation changed existing API credentials or the login PAT")
		}
		if err := os.WriteFile(initConfig, []byte("frontend_redirect_uris: [https://extra.example/auth/callback]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(handoffInterval)
		synctest.Wait()
		if client.checks != 3 || len(client.redirectURIs) != 2 || client.redirectURIs[0] != "https://extra.example/auth/callback" {
			t.Fatalf("the settings-only check must reload the redirects, got %v after %d checks", client.redirectURIs, client.checks)
		}
		if patches != 1 || store.writes != 2 || data[output.RevisionKey()] != rev {
			t.Fatalf("the settings-only check must leave the Secret and Deployment alone, got %d Secret writes and %d Deployment patches in total", store.writes, patches)
		}
	})
}

// Run the fake Kubernetes HTTP handler synchronously on the loop test's clock.
type deploymentTransport http.HandlerFunc

func (d deploymentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	w := httptest.NewRecorder()
	d(w, req)
	return w.Result(), nil
}

type appTestClient struct {
	*rotationTestClient
	t                                *testing.T
	apiErr, bffErr                   error
	checks, creations, deactivations int
	reissues                         int
	redirectURIs                     []string
}

func (c *appTestClient) GetOrCreateAPIApp(_ context.Context, _, storedID string) (string, string, error) {
	if storedID != "api-id" {
		c.t.Errorf("API lookup got stored ID %q, want api-id", storedID)
	}
	if c.apiErr != nil {
		return "", "", c.apiErr
	}
	return "api-id", "", nil
}

func (c *appTestClient) WaitForOIDCProjection(id string, _ time.Duration) bool {
	return id == "bff-id"
}

func (c *appTestClient) GetOrCreateBFFApp(_ context.Context, _ string, stored zitadel.BFFCredentials, redirectURIs, _ []string, _ string) (string, string, error) {
	c.checks++
	c.redirectURIs = redirectURIs
	if c.creations > 0 && stored.HaveSecret {
		return "bff-id", "", c.bffErr
	}
	if stored.HaveSecret || (c.creations > 0) != stored.MayIssue {
		c.t.Errorf("BFF lookup number %d after %d creations got %+v", c.checks, c.creations, stored)
	}
	if stored.BeforeIssue != nil {
		if err := stored.BeforeIssue(); err != nil {
			return "", "", err
		}
	}
	if c.creations > 0 {
		c.reissues++
		return "bff-id", "bff-secret-2", nil
	}
	c.creations++
	return "bff-id", "bff-secret", nil
}

func (c *appTestClient) DeactivatePublicFrontendApp(context.Context, string) error {
	if c.deactivations == 0 {
		c.deactivations++
	}
	return nil
}

// appTestStore refuses the write attempts listed in refuse, counted from 1.
type appTestStore struct {
	firstBootStore
	refuse           []int
	attempts, writes int
}

func TestAppReconcilerContinuesAfterUnresolvedAPIApp(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "stackweaver")
	t.Setenv("K8S_KEY_CLIENT_ID", "client-id")
	t.Setenv("K8S_KEY_CLIENT_SECRET", "client-secret")
	t.Setenv("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
	t.Setenv("K8S_KEY_BFF_CLIENT_SECRET", "bff-client-secret")
	data := map[string]string{
		"client-id": "api-id", "client-secret": "api-secret",
		"bff-client-id": "bff-id", "bff-client-secret": "bff-secret",
		output.RevisionKey(): "original",
	}
	store := &appTestStore{firstBootStore: firstBootStore{data: data}}
	apps := appReconciler{projectRoot: t.TempDir(), projectID: "proj", store: store, writeSecret: store}
	mismatch := errors.New("resolving the stored API app: app not found")
	client := &appTestClient{t: t, apiErr: mismatch, creations: 1}
	if err := apps.reconcile(t.Context(), client); !errors.Is(err, mismatch) {
		t.Fatalf("want the API lookup error, got %v", err)
	}
	if client.checks != 1 || client.deactivations != 1 {
		t.Fatalf("a stale API ID blocked the BFF or public app check, got %d BFF checks and %d deactivations",
			client.checks, client.deactivations)
	}
	if store.attempts != 0 || data[output.RevisionKey()] != "original" {
		t.Fatal("an API lookup failure with working BFF credentials changed the Secret")
	}
}

func TestAppReconcilerDiscardsSupersededCredentials(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "stackweaver")
	t.Setenv("K8S_KEY_CLIENT_ID", "client-id")
	t.Setenv("K8S_KEY_CLIENT_SECRET", "client-secret")
	t.Setenv("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
	t.Setenv("K8S_KEY_BFF_CLIENT_SECRET", "bff-client-secret")
	for _, tt := range []struct {
		name, id, secret string
	}{
		{"operator repair", "bff-id", "operator-secret"},
		{"already published", "bff-id", "bff-secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := map[string]string{
				"client-id": "api-id", "client-secret": "api-secret",
				output.RevisionKey(): "original",
			}
			store := &appTestStore{firstBootStore: firstBootStore{data: data}, refuse: []int{2}}
			apps := appReconciler{projectRoot: t.TempDir(), projectID: "proj", store: store, writeSecret: store}
			client := &appTestClient{t: t}
			if err := apps.reconcile(t.Context(), client); err == nil || client.creations != 1 || store.attempts != 2 {
				t.Fatalf("want issued credentials and a rejected Secret write, got %v", err)
			}

			data["bff-client-id"], data["bff-client-secret"] = tt.id, tt.secret
			data[output.RevisionKey()] = "published"
			if err := apps.flush(); err != nil {
				t.Fatal(err)
			}
			if data["bff-client-id"] != tt.id || data["bff-client-secret"] != tt.secret ||
				data[output.RevisionKey()] != "published" || data[output.BFFIssueKey] != "" {
				t.Fatal("retry replaced the published BFF credentials or advanced their revision")
			}
			delete(data, "bff-client-id")
			delete(data, "bff-client-secret")
			if err := apps.flush(); err != nil || data["bff-client-id"] != "" {
				t.Fatalf("retry retained a candidate after seeing published credentials, got %v", err)
			}
		})
	}
}

func appTestSetup(t *testing.T, refuse ...int) (*appTestStore, *appReconciler) {
	t.Helper()
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "stackweaver")
	for key, name := range map[string]string{
		"K8S_KEY_CLIENT_ID": "client-id", "K8S_KEY_CLIENT_SECRET": "client-secret",
		"K8S_KEY_BFF_CLIENT_ID": "bff-client-id", "K8S_KEY_BFF_CLIENT_SECRET": "bff-client-secret",
		"K8S_KEY_LOGIN_SERVICE_USER_TOKEN": "login-token", "K8S_KEY_LOGIN_SERVICE_USER_TOKEN_ID": "login-token-id",
		"K8S_KEY_WEBHOOK_IDP_SYNC_KEY": "idp-sync-key", "K8S_KEY_WEBHOOK_COMPLEMENT_TOKEN_KEY": "complement-token-key",
	} {
		t.Setenv(key, name)
	}
	store := &appTestStore{firstBootStore: firstBootStore{data: map[string]string{"client-id": "api-id", "client-secret": "api-secret"}}, refuse: refuse}
	return store, &appReconciler{projectRoot: t.TempDir(), projectID: "proj", store: store, writeSecret: store}
}

func TestAppReconcilerCreatesNoBFFAppWithoutItsMarker(t *testing.T) {
	store, apps := appTestSetup(t, 1)
	client := &appTestClient{t: t}
	if err := apps.reconcile(t.Context(), client); err == nil || client.creations != 0 {
		t.Fatalf("created %d apps although the marker was refused, error %v", client.creations, err)
	}
	if err := apps.reconcile(t.Context(), client); err != nil || client.creations != 1 || store.data["bff-client-secret"] != "bff-secret" {
		t.Fatalf("the next pass must create the app and store its secret, got %d creations and %v", client.creations, err)
	}
}

// A process that stops between the app's creation and the Secret write takes the only copy of the
// client secret with it. The marker it left lets the next process issue another one.
func TestAppReconcilerIssuesANewSecretAfterARestart(t *testing.T) {
	store, apps := appTestSetup(t, 2)
	client := &appTestClient{t: t}
	if err := apps.reconcile(t.Context(), client); err == nil {
		t.Fatal("want the refused Secret write reported")
	}
	restarted := &appReconciler{projectRoot: apps.projectRoot, projectID: "proj", store: store, writeSecret: store}
	if err := restarted.reconcile(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	if client.reissues != 1 || store.data["bff-client-secret"] != "bff-secret-2" || store.data[output.BFFIssueKey] != "" {
		t.Fatalf("got %d new secrets and marker %q", client.reissues, store.data[output.BFFIssueKey])
	}
	// The marker is gone, so a secret that disappears later is the operator's to recover.
	delete(store.data, "bff-client-secret")
	observed, err := readAppCredentials(store)
	if err != nil {
		t.Fatal(err)
	}
	restarted.observedApps = observed
	if creds := restarted.bffCredentials(); creds.MayIssue || creds.HaveSecret || creds.ClientID != "bff-id" {
		t.Fatalf("a secret lost without a marker must not be replaced, got %+v", creds)
	}
}

func TestAppReconcilerKeepsEverythingStartupIssuedUntilItIsStored(t *testing.T) {
	store, apps := appTestSetup(t, 2)
	client := &appTestClient{t: t}
	if err := apps.provision(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	apps.login = output.LoginToken{Token: "login", ID: "login-1"}
	store.data["idp-sync-key"] = "idp"
	store.data["complement-token-key"] = "complement"
	if err := apps.flush(); err == nil {
		t.Fatal("want the refused Secret write reported")
	}
	if err := apps.reconcile(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"bff-client-id": "bff-id", "bff-client-secret": "bff-secret", "login-token": "login", "login-token-id": "login-1",
		"idp-sync-key": "idp", "complement-token-key": "complement",
	} {
		if store.data[key] != want {
			t.Errorf("%s was not stored by the retry", key)
		}
	}
	if client.creations != 1 || client.reissues != 0 || client.deactivations != 1 {
		t.Errorf("got %d creations, %d new secrets, %d deactivations", client.creations, client.reissues, client.deactivations)
	}
}

func TestAppReconcilerRetiresThePublicAppWhenSettingsFail(t *testing.T) {
	store, apps := appTestSetup(t)
	store.data["bff-client-id"], store.data["bff-client-secret"] = "bff-id", "bff-secret"
	client := &appTestClient{t: t, creations: 1, bffErr: errors.New("updating the BFF app: refused")}
	if err := apps.reconcile(t.Context(), client); !errors.Is(err, client.bffErr) || client.deactivations != 1 {
		t.Fatalf("got %d deactivations and error %v", client.deactivations, err)
	}
}

func (s *appTestStore) UpdateSecret(_, _ string, build func(map[string]string) map[string]string) (bool, error) {
	patch := build(s.data)
	if len(patch) == 0 {
		return false, nil
	}
	s.attempts++
	if slices.Contains(s.refuse, s.attempts) {
		return false, errors.New("patching the Secret: temporarily unavailable")
	}
	s.writes++
	_, err := s.WriteIfUnchanged("1", patch)
	return err == nil, err
}

func (c *rotationTestClient) MyUserID(ctx context.Context) (string, error) {
	if c.closed {
		return "", errors.New("admin client is closed")
	}
	if c.waitForAuth {
		<-ctx.Done()
	}
	c.authenticated = ctx.Err() == nil
	return "admin", ctx.Err()
}

func (c *rotationTestClient) LoginServiceUserID(ctx context.Context) (string, error) {
	return "login", ctx.Err()
}

func (c *rotationTestClient) List(ctx context.Context, user string) ([]rotation.PAT, error) {
	return c.list(ctx, user)
}

func (c *rotationTestClient) Add(_ context.Context, user string, _ time.Time) (string, string, error) {
	return c.add(user)
}

func (c *rotationTestClient) Remove(ctx context.Context, user, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.remove(user, id)
}

func (c *rotationTestClient) Close() error {
	c.closed = true
	return nil
}

func TestRotateResumesPendingBootstrap(t *testing.T) {
	bootstrapExpiry := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		pats         []rotation.PAT
		wantRemoval  bool
		wantError    bool
		wantPending  bool
		adminTimeout bool
	}{
		{name: "admin timeout", wantError: true, adminTimeout: true},
		{name: "exchange", pats: []rotation.PAT{{ID: "bootstrap-id", Expires: bootstrapExpiry}}, wantRemoval: true},
		{name: "recovery", pats: []rotation.PAT{{ID: "manual-id", Expires: now.Add(rotation.Lifetime)}}, wantPending: true},
		{name: "ambiguous expiry", pats: []rotation.PAT{
			{ID: "bootstrap-id", Expires: bootstrapExpiry},
			{ID: "other-id", Expires: bootstrapExpiry},
		}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
			t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
			t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN", "login-service-user-token")
			t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN_ID", "login-service-user-token-id")
			synctest.Test(t, func(t *testing.T) {
				data := map[string]string{
					"admin-pat":              "current",
					rotation.BootstrapIDKey:  rotation.BootstrapPending,
					output.LoginTokenKey():   "login-token",
					output.LoginTokenIDKey(): "login-id",
				}
				loginChecked, removed := false, false
				list := func(ctx context.Context, user string) ([]rotation.PAT, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if user == "login" {
						loginChecked = true
						return []rotation.PAT{{ID: "login-id", Expires: now.Add(rotation.Lifetime)}}, nil
					}
					return tc.pats, nil
				}
				current := &rotationTestClient{list: list, waitForAuth: tc.adminTimeout, add: func(user string) (string, string, error) {
					if user != "admin" {
						t.Fatalf("creating unexpected token for %s", user)
					}
					return "replacement-id", "replacement", nil
				}}
				current.remove = func(_, _ string) error {
					t.Fatal("removal used the initial client")
					return nil
				}
				next := &rotationTestClient{list: list}
				next.remove = func(user, id string) error {
					if user != "admin" || id != "bootstrap-id" || !current.closed || !next.authenticated {
						t.Fatalf("unexpected removal of %s for %s before client handoff", id, user)
					}
					removed = true
					return nil
				}
				r := tokenRotator{
					store: firstBootStore{data: data}, now: func() time.Time { return now },
					newClient: func(token string) (rotationClient, error) {
						if token != "replacement" {
							t.Fatal("opening client with unexpected token")
						}
						return next, nil
					},
				}
				client, token, err := r.rotate(t.Context(), current, "current")
				if !loginChecked {
					t.Error("login PAT was not checked")
				}
				if tc.wantError {
					if err == nil || removed || data[rotation.BootstrapIDKey] != rotation.BootstrapPending {
						t.Fatalf("pending exchange returned %v, removed = %t, marker = %q", err, removed, data[rotation.BootstrapIDKey])
					}
					return
				}
				if client != next || token != "replacement" || data["admin-pat-id"] != "replacement-id" {
					t.Fatalf("replacement was not published and adopted, err = %v", err)
				}
				wantMarker := ""
				if tc.wantPending {
					wantMarker = rotation.BootstrapPending
				}
				if removed != tc.wantRemoval || data[rotation.BootstrapIDKey] != wantMarker || (err != nil) != tc.wantPending {
					t.Fatalf("removed = %t, marker = %q, err = %v", removed, data[rotation.BootstrapIDKey], err)
				}
			})
		})
	}
}

func TestRotateRetiresBootstrapAfterTheInitialListWindow(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		data := map[string]string{
			"admin-pat":             "bootstrap",
			rotation.BootstrapIDKey: rotation.BootstrapPending,
		}
		issued := false
		list := func(context.Context, string) ([]rotation.PAT, error) {
			var pats []rotation.PAT
			if issued {
				pats = append(pats, rotation.PAT{ID: "replacement-id", Expires: start.Add(rotation.Lifetime)})
			}
			if time.Since(start) > tokenCheckTimeout {
				pats = append(pats, rotation.PAT{
					ID: "bootstrap-id", Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
				})
			}
			return pats, nil
		}
		bootstrap := &rotationTestClient{list: list, add: func(string) (string, string, error) {
			issued = true
			return "replacement-id", "replacement", nil
		}}
		removed := false
		next := &rotationTestClient{list: list, add: func(string) (string, string, error) {
			t.Fatal("the current replacement was still valid")
			return "", "", nil
		}}
		next.remove = func(user, id string) error {
			if user != "admin" || id != "bootstrap-id" || !next.authenticated || data[rotation.BootstrapIDKey] != id {
				t.Fatalf("unexpected removal of %s for %s", id, user)
			}
			removed = true
			return nil
		}
		r := tokenRotator{store: firstBootStore{data: data}, now: time.Now, newClient: func(token string) (rotationClient, error) {
			if token != "replacement" {
				t.Fatal("opening client with unexpected token")
			}
			return next, nil
		}}

		ctx, cancel := context.WithTimeout(t.Context(), tokenCheckTimeout)
		client, token, err := r.rotateAdmin(ctx, bootstrap, "bootstrap")
		cancel()
		if client != next || token != "replacement" || data["admin-pat-id"] != "replacement-id" {
			t.Fatalf("the replacement was not stored and adopted, err = %v", err)
		}
		if data[rotation.BootstrapIDKey] == "" || removed {
			t.Fatalf("marker = %q, removed = %t with the bootstrap still missing from the list", data[rotation.BootstrapIDKey], removed)
		}

		time.Sleep(handoffInterval)
		if _, _, err := r.rotateAdmin(t.Context(), client, token); err != nil {
			t.Fatal(err)
		}
		if data[rotation.BootstrapIDKey] != "" || !removed {
			t.Fatalf("marker = %q, removed = %t after the bootstrap appeared", data[rotation.BootstrapIDKey], removed)
		}
	})
}

func TestRotateRenewsAdminWhileBootstrapRemovalFails(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		now := time.Now()
		data := map[string]string{
			"admin-pat":             "current",
			"admin-pat-id":          "current-id",
			rotation.BootstrapIDKey: "bootstrap-id",
		}
		unavailable := errors.New("removing the PAT: temporarily unavailable")
		currentAttempts, nextAttempts := 0, 0
		current := &rotationTestClient{
			list: func(context.Context, string) ([]rotation.PAT, error) {
				return []rotation.PAT{{ID: "current-id", Expires: now.Add(24 * time.Hour)}}, nil
			},
			add: func(string) (string, string, error) { return "next-id", "next", nil },
			remove: func(_, _ string) error {
				currentAttempts++
				return unavailable
			},
		}
		next := &rotationTestClient{}
		next.remove = func(user, id string) error {
			if user != "admin" || id != "bootstrap-id" || !current.closed || !next.authenticated {
				t.Fatalf("unexpected removal of %s for %s before publishing and adopting the renewal", id, user)
			}
			nextAttempts++
			return unavailable
		}
		r := tokenRotator{store: firstBootStore{data: data}, now: time.Now, newClient: func(token string) (rotationClient, error) {
			if token != "next" {
				t.Fatal("opening client with unexpected token")
			}
			return next, nil
		}}

		client, token, err := r.rotateAdmin(ctx, current, "current")
		if client != next || token != "next" || data["admin-pat"] != "next" || data["admin-pat-id"] != "next-id" {
			t.Fatalf("the expiring admin PAT was not renewed, err = %v", err)
		}
		if !errors.Is(err, unavailable) || data[rotation.BootstrapIDKey] != "bootstrap-id" || nextAttempts < 2 || currentAttempts != 0 {
			t.Fatalf("marker = %q, old attempts = %d, new attempts = %d, err = %v", data[rotation.BootstrapIDKey], currentAttempts, nextAttempts, err)
		}
	})
}

func TestRotateAttemptsBootstrapRetirementWhenAdminRenewalFails(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	renewalErr := errors.New("renewal unavailable")
	removalErr := errors.New("removal unavailable")
	for _, tt := range []struct {
		name        string
		listErr     error
		listTimeout bool
		removeErr   error
	}{
		{name: "listing fails", listErr: renewalErr},
		{name: "listing times out", listErr: context.DeadlineExceeded, listTimeout: true},
		{name: "creation fails"},
		{name: "renewal and removal fail", listErr: renewalErr, removeErr: removalErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				data := map[string]string{
					"admin-pat":             "current",
					"admin-pat-id":          "current-id",
					rotation.BootstrapIDKey: "bootstrap-id",
				}
				current := &rotationTestClient{
					list: func(ctx context.Context, user string) ([]rotation.PAT, error) {
						if user == "login" {
							return []rotation.PAT{{ID: "login-id", Expires: time.Now().Add(rotation.Lifetime)}}, nil
						}
						if tt.listTimeout {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, tt.listErr
					},
					add: func(string) (string, string, error) { return "", "", renewalErr },
				}
				data[output.LoginTokenKey()] = "login"
				data[output.LoginTokenIDKey()] = "login-id"
				r := tokenRotator{store: firstBootStore{data: data}, now: time.Now}
				attempted := false
				current.remove = func(user, id string) error {
					if user != "admin" || id != "bootstrap-id" || !current.authenticated || current.closed {
						t.Fatalf("unexpected removal of %s for %s", id, user)
					}
					attempted = true
					return tt.removeErr
				}

				client, token, err := r.rotate(t.Context(), current, "current")
				if !attempted {
					t.Fatalf("bootstrap removal was skipped after renewal error: %v", err)
				}
				wantRenewal := renewalErr
				if tt.listErr != nil {
					wantRenewal = tt.listErr
				}
				if !errors.Is(err, wantRenewal) || (tt.removeErr != nil && !errors.Is(err, tt.removeErr)) {
					t.Fatalf("rotation error = %v, want renewal error %v and removal error %v", err, wantRenewal, tt.removeErr)
				}
				wantMarker := ""
				if tt.removeErr != nil {
					wantMarker = "bootstrap-id"
				}
				if client != current || token != "current" || data["admin-pat"] != "current" ||
					data["admin-pat-id"] != "current-id" || data[rotation.BootstrapIDKey] != wantMarker {
					t.Fatalf("bootstrap marker = %q, want %q with the original replacement still active", data[rotation.BootstrapIDKey], wantMarker)
				}
			})
		})
	}
}
