// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	applicationV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/application/v2"
	"google.golang.org/grpc"
)

// fakeApps is an in-memory ApplicationService holding apps by name. It embeds the interface so the
// calls the provisioning code does not make panic if they are ever reached.
type fakeApps struct {
	applicationV2.ApplicationServiceClient

	apps         map[string]*applicationV2.Application // by name
	listErr      error
	created      *applicationV2.CreateOIDCApplicationRequest
	updated      *applicationV2.UpdateOIDCApplicationConfigurationRequest
	afterList    func()
	beforeUpdate func()
	updateErr    error
	updates      int
	regenerated  int
	deactivated  []string
}

func newFakeApps() *fakeApps { return &fakeApps{apps: map[string]*applicationV2.Application{}} }

func nameFilter(req *applicationV2.ListApplicationsRequest) string {
	for _, f := range req.GetFilters() {
		if n := f.GetNameFilter(); n != nil {
			return n.GetName()
		}
	}
	return ""
}

func (f *fakeApps) ListApplications(_ context.Context, in *applicationV2.ListApplicationsRequest, _ ...grpc.CallOption) (*applicationV2.ListApplicationsResponse, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.afterList != nil {
		defer f.afterList()
	}
	for _, filter := range in.GetFilters() {
		if id := filter.GetClientIdFilter().GetClientId(); id != "" {
			for _, app := range f.apps {
				if app.GetOidcConfiguration().GetClientId() == id {
					return &applicationV2.ListApplicationsResponse{Applications: []*applicationV2.Application{app}}, nil
				}
			}
			return &applicationV2.ListApplicationsResponse{}, nil
		}
	}
	if app, ok := f.apps[nameFilter(in)]; ok {
		return &applicationV2.ListApplicationsResponse{Applications: []*applicationV2.Application{app}}, nil
	}
	return &applicationV2.ListApplicationsResponse{}, nil
}

func TestGetOrCreateAPIApp_DoesNotCreateWhenTheLookupFails(t *testing.T) {
	f := newFakeApps()
	f.listErr = errors.New("application list unavailable")
	if _, _, err := clientWithApps(f).GetOrCreateAPIApp(t.Context(), "proj", ""); !errors.Is(err, f.listErr) {
		t.Errorf("lookup error = %v, want %v", err, f.listErr)
	}
	if len(f.apps) != 0 {
		t.Error("created an API app without confirming it was absent")
	}
}

func TestGetOrCreateAPIApp_UsesStoredApplicationID(t *testing.T) {
	f := newFakeApps()
	f.apps["Renamed API"] = &applicationV2.Application{
		ApplicationId: "stored-api-id", ProjectId: "proj", Name: "Renamed API",
		Configuration: &applicationV2.Application_ApiConfiguration{ApiConfiguration: &applicationV2.APIConfiguration{}},
	}
	client := clientWithApps(f)
	id, secret, err := client.GetOrCreateAPIApp(t.Context(), "proj", "stored-api-id")
	if err != nil || id != "stored-api-id" || secret != "" || len(f.apps) != 1 {
		t.Fatalf("looking up the renamed API app changed its credentials or created another app, got %v", err)
	}
}

func TestGetOrCreateBFFApp_UsesStoredClientID(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	id, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, "")
	if err != nil {
		t.Fatal(err)
	}
	original := f.apps[bffAppName]
	original.Name = "Renamed BFF"
	f.apps[original.Name] = original
	delete(f.apps, bffAppName)

	reusedID, secret, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{ClientID: id, HaveSecret: true}, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil || reusedID != id || secret != "" || f.regenerated != 0 || len(f.apps) != 1 ||
		original.GetOidcConfiguration().GetBackChannelLogoutUri() != bffBackChan {
		t.Fatalf("looking up the renamed BFF app must repair it and reuse its credentials, got %v", err)
	}
}

func TestGetOrCreateApps_StopsOnUnresolvedStoredIdentity(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	if _, _, err := client.GetOrCreateAPIApp(t.Context(), "proj", "missing-api-id"); err == nil {
		t.Error("API lookup accepted a missing stored application ID")
	}
	if _, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{ClientID: "missing-bff-id", HaveSecret: true}, bffRedirect, bffPostLogout, bffBackChan); err == nil {
		t.Error("BFF lookup accepted a missing stored client ID")
	}
	if len(f.apps) != 0 || f.regenerated != 0 {
		t.Fatal("an unresolved identity led to app creation or secret generation")
	}
}

func (f *fakeApps) byID(id string) *applicationV2.Application {
	for _, a := range f.apps {
		if a.GetApplicationId() == id {
			return a
		}
	}
	return nil
}

func (f *fakeApps) GetApplication(_ context.Context, in *applicationV2.GetApplicationRequest, _ ...grpc.CallOption) (*applicationV2.GetApplicationResponse, error) {
	return &applicationV2.GetApplicationResponse{Application: f.byID(in.GetApplicationId())}, nil
}

func (f *fakeApps) CreateApplication(_ context.Context, in *applicationV2.CreateApplicationRequest, _ ...grpc.CallOption) (*applicationV2.CreateApplicationResponse, error) {
	cfg := in.GetOidcConfiguration()
	f.created = cfg
	app := &applicationV2.Application{
		ApplicationId: "app-" + in.GetName(),
		ProjectId:     in.GetProjectId(),
		Name:          in.GetName(),
		State:         applicationV2.ApplicationState_APPLICATION_STATE_ACTIVE,
		Configuration: &applicationV2.Application_OidcConfiguration{OidcConfiguration: &applicationV2.OIDCConfiguration{
			ClientId:                 "client-" + in.GetName(),
			RedirectUris:             cfg.GetRedirectUris(),
			PostLogoutRedirectUris:   cfg.GetPostLogoutRedirectUris(),
			IdTokenUserinfoAssertion: cfg.GetIdTokenUserinfoAssertion(),
			BackChannelLogoutUri:     cfg.GetBackChannelLogoutUri(),
			AuthMethodType:           cfg.GetAuthMethodType(),
			GrantTypes:               cfg.GetGrantTypes(),
			AccessTokenType:          cfg.GetAccessTokenType(),
		}},
	}
	f.apps[in.GetName()] = app
	return &applicationV2.CreateApplicationResponse{
		ApplicationId: app.GetApplicationId(),
		ApplicationType: &applicationV2.CreateApplicationResponse_OidcConfiguration{OidcConfiguration: &applicationV2.CreateOIDCApplicationResponse{
			ClientId: "client-" + in.GetName(), ClientSecret: "secret-at-create",
		}},
	}, nil
}

func (f *fakeApps) UpdateApplication(_ context.Context, in *applicationV2.UpdateApplicationRequest, _ ...grpc.CallOption) (*applicationV2.UpdateApplicationResponse, error) {
	if f.beforeUpdate != nil {
		f.beforeUpdate()
	}
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	u := in.GetOidcConfiguration()
	f.updated = u
	f.updates++
	// Apply the update, so a later run sees what an earlier one wrote, as it would in Zitadel.
	if a := f.byID(in.GetApplicationId()); a != nil && u != nil {
		cfg := a.GetOidcConfiguration()
		if len(u.GetRedirectUris()) > 0 {
			cfg.RedirectUris = u.GetRedirectUris()
		}
		if len(u.GetPostLogoutRedirectUris()) > 0 {
			cfg.PostLogoutRedirectUris = u.GetPostLogoutRedirectUris()
		}
		cfg.GrantTypes = u.GetGrantTypes()
		if u.AuthMethodType != nil {
			cfg.AuthMethodType = u.GetAuthMethodType()
		}
		if u.AccessTokenType != nil {
			cfg.AccessTokenType = u.GetAccessTokenType()
		}
		if u.IdTokenUserinfoAssertion != nil {
			cfg.IdTokenUserinfoAssertion = u.GetIdTokenUserinfoAssertion()
		}
		if u.BackChannelLogoutUri != nil {
			cfg.BackChannelLogoutUri = u.GetBackChannelLogoutUri()
		}
	}
	return &applicationV2.UpdateApplicationResponse{}, nil
}

func (f *fakeApps) GenerateClientSecret(_ context.Context, _ *applicationV2.GenerateClientSecretRequest, _ ...grpc.CallOption) (*applicationV2.GenerateClientSecretResponse, error) {
	f.regenerated++
	return &applicationV2.GenerateClientSecretResponse{ClientSecret: "secret-regenerated"}, nil
}

func (f *fakeApps) DeactivateApplication(_ context.Context, in *applicationV2.DeactivateApplicationRequest, _ ...grpc.CallOption) (*applicationV2.DeactivateApplicationResponse, error) {
	f.deactivated = append(f.deactivated, in.GetApplicationId())
	if a := f.byID(in.GetApplicationId()); a != nil {
		a.State = applicationV2.ApplicationState_APPLICATION_STATE_INACTIVE
	}
	return &applicationV2.DeactivateApplicationResponse{}, nil
}

func clientWithApps(f *fakeApps) *Client {
	return &Client{ctx: context.Background(), applicationService: f}
}

var (
	bffRedirect   = []string{"https://app.example.com/auth/callback"}
	bffPostLogout = []string{"https://app.example.com"}
	bffBackChan   = "https://app.example.com/auth/oidc/end-session"
)

// A new install gets a confidential web app: Basic client authentication, the authorization-code
// grant only (no refresh token, since the BFF never requests offline_access), JWT access tokens
// (for the sso_groups claim), ID-token userinfo assertion (so the code-flow ID token carries
// email_verified), and the back-channel logout URI. Its client id and secret come back.
func TestGetOrCreateBFFApp_CreatesAConfidentialClient(t *testing.T) {
	f := newFakeApps()
	id, secret, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatalf("GetOrCreateBFFApp: %v", err)
	}
	if id == "" || secret != "secret-at-create" {
		t.Fatalf("want the created client id and secret, got %q, %q", id, secret)
	}
	c := f.created
	if c == nil {
		t.Fatalf("no app was created")
	}
	if c.GetAuthMethodType() != applicationV2.OIDCAuthMethodType_OIDC_AUTH_METHOD_TYPE_BASIC {
		t.Errorf("auth method = %v, want BASIC", c.GetAuthMethodType())
	}
	if !slices.Equal(c.GetGrantTypes(), []applicationV2.OIDCGrantType{applicationV2.OIDCGrantType_OIDC_GRANT_TYPE_AUTHORIZATION_CODE}) {
		t.Errorf("grant types = %v, want the authorization-code grant only", c.GetGrantTypes())
	}
	if c.GetAccessTokenType() != applicationV2.OIDCTokenType_OIDC_TOKEN_TYPE_JWT {
		t.Errorf("access token type = %v, want JWT", c.GetAccessTokenType())
	}
	if !c.GetIdTokenUserinfoAssertion() {
		t.Errorf("ID-token userinfo assertion must be on")
	}
	if c.GetBackChannelLogoutUri() != bffBackChan {
		t.Errorf("back-channel URI = %q, want %q", c.GetBackChannelLogoutUri(), bffBackChan)
	}
	if !slices.Equal(c.GetRedirectUris(), bffRedirect) || !slices.Equal(c.GetPostLogoutRedirectUris(), bffPostLogout) {
		t.Errorf("redirect URIs not set as given")
	}
}

// An existing app with its secret already stored is reconciled, and no new secret is generated.
func TestGetOrCreateBFFApp_ReconcilesAnExistingApp(t *testing.T) {
	f := newFakeApps()
	originalID, _, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	f.created = nil
	cfg := f.apps[bffAppName].GetOidcConfiguration()
	operatorRedirect := "https://operator.example.com/auth/callback"
	operatorPostLogout := "https://operator.example.com"
	cfg.RedirectUris = append(slices.Clone(cfg.GetRedirectUris()), operatorRedirect)
	cfg.PostLogoutRedirectUris = append(slices.Clone(cfg.GetPostLogoutRedirectUris()), operatorPostLogout)

	id, secret, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{HaveSecret: true}, append(bffRedirect, "https://other.example.com/auth/callback"), bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if f.created != nil {
		t.Fatalf("an existing app must not be created again")
	}
	if id != originalID || secret != "" {
		t.Fatal("reconciling replaced the existing client ID or secret")
	}
	if f.regenerated != 0 {
		t.Fatalf("a stored secret must not be regenerated")
	}
	if f.updated == nil || !slices.Contains(f.updated.GetRedirectUris(), "https://other.example.com/auth/callback") {
		t.Fatalf("a missing redirect URI must be added")
	}
	if !slices.Contains(cfg.GetRedirectUris(), operatorRedirect) || !slices.Contains(cfg.GetPostLogoutRedirectUris(), operatorPostLogout) {
		t.Fatal("reconciling removed a redirect or post-logout URI set in the console")
	}
	if f.updated.IdTokenUserinfoAssertion == nil || !*f.updated.IdTokenUserinfoAssertion {
		t.Errorf("reconcile must keep ID-token userinfo assertion on")
	}
	if f.updated.BackChannelLogoutUri == nil || *f.updated.BackChannelLogoutUri != bffBackChan {
		t.Errorf("reconcile must keep the back-channel URI")
	}
}

// With no back-channel URI configured (the Compose example), reconciling keeps the URI the app has,
// which an operator may have set in the console, instead of clearing it.
func TestGetOrCreateBFFApp_KeepsAConsoleBackChannelURI(t *testing.T) {
	f := newFakeApps()
	if _, _, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, bffBackChan); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if _, _, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{HaveSecret: true}, append(bffRedirect, "https://other.example.com/auth/callback"), bffPostLogout, ""); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if f.updated == nil || f.updated.BackChannelLogoutUri != nil {
		t.Fatalf("with no back-channel URI configured the update must leave the field out, got %v", f.updated)
	}
}

func TestGetOrCreateBFFApp_KeepsConcurrentConsoleURIEdits(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	if _, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, ""); err != nil {
		t.Fatal(err)
	}
	cfg := f.apps[bffAppName].GetOidcConfiguration()
	operatorRedirects := append(slices.Clone(bffRedirect), "https://operator.example.com/auth/callback")
	operatorPostLogout := append(slices.Clone(bffPostLogout), "https://operator.example.com")
	f.beforeUpdate = func() {
		cfg.RedirectUris = operatorRedirects
		cfg.PostLogoutRedirectUris = operatorPostLogout
	}
	if _, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{HaveSecret: true}, bffRedirect, bffPostLogout, bffBackChan); err != nil {
		t.Fatal(err)
	}
	if cfg.GetBackChannelLogoutUri() != bffBackChan {
		t.Fatal("the back-channel logout URI was not repaired")
	}
	if !slices.Equal(cfg.GetRedirectUris(), operatorRedirects) || !slices.Equal(cfg.GetPostLogoutRedirectUris(), operatorPostLogout) {
		t.Fatal("repairing the back-channel URI reverted a concurrent console edit")
	}
}

// A configured address that is missing is added on Kubernetes too, next to the ones an operator
// added in the console since the previous pass.
func TestGetOrCreateBFFApp_AddsMissingURIsToTheCurrentLists(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	id, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatal(err)
	}
	// The console edit lands after the app list was read, so only a second read sees it.
	cfg := f.apps[bffAppName].GetOidcConfiguration()
	wantRedirects := []string{bffRedirect[0], "https://operator.example.com/auth/callback", "https://new.example.com/auth/callback"}
	wantPostLogout := []string{bffPostLogout[0], "https://operator.example.com", "https://new.example.com"}
	f.afterList = func() {
		cfg.RedirectUris, cfg.PostLogoutRedirectUris = wantRedirects[:2], wantPostLogout[:2]
	}
	gotID, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{ClientID: id, HaveSecret: true},
		[]string{"https://new.example.com/auth/callback"}, []string{"https://new.example.com"}, bffBackChan)
	if err != nil || gotID != id {
		t.Fatalf("a missing address must be added and the client ID returned, got %q, %v", gotID, err)
	}
	if !slices.Equal(cfg.GetRedirectUris(), wantRedirects) || !slices.Equal(cfg.GetPostLogoutRedirectUris(), wantPostLogout) {
		t.Fatalf("addresses = %v and %v, want %v and %v", cfg.GetRedirectUris(), cfg.GetPostLogoutRedirectUris(), wantRedirects, wantPostLogout)
	}
}

// The caller retires the public client once it knows the BFF client, so a settings update that
// Zitadel refuses must not hide which client that is.
func TestGetOrCreateBFFApp_ReturnsTheClientWhenAnUpdateFails(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	id, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, "")
	if err != nil {
		t.Fatal(err)
	}
	f.updateErr = errors.New("update refused")
	gotID, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{ClientID: id, HaveSecret: true}, bffRedirect, bffPostLogout, bffBackChan)
	if !errors.Is(err, f.updateErr) || gotID != id {
		t.Fatalf("got client %q and error %v, want %q and the update error", gotID, err, id)
	}
}

// The Compose installs run on localhost and get its redirect; a deployment that names its own
// redirect (the Helm chart) gets none, so an https install's app is not in development mode.
func TestDefaultRedirectURIs_LocalhostOnlyWhenAsked(t *testing.T) {
	r, p := DefaultRedirectURIs([]string{"https://sw.example.com/auth/callback"}, []string{"https://sw.example.com"}, false)
	if slices.ContainsFunc(append(r, p...), func(u string) bool { return strings.Contains(u, "localhost") }) {
		t.Fatalf("a deployment with its own redirect got a localhost URI: %v %v", r, p)
	}
	if usesPlainHTTP(r, p) {
		t.Fatalf("an https install's app would be put in development mode")
	}
	f := newFakeApps()
	if _, _, err := clientWithApps(f).GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, r, p, bffBackChan); err != nil {
		t.Fatalf("GetOrCreateBFFApp: %v", err)
	}
	if f.created.GetDevelopmentMode() {
		t.Fatalf("the https install's app was created in development mode")
	}

	r, p = DefaultRedirectURIs(nil, nil, true)
	if !slices.Contains(r, "http://localhost:5173/auth/callback") || !slices.Contains(p, "http://localhost:5173") {
		t.Fatalf("a Compose install lost its localhost redirect: %v %v", r, p)
	}
}

func TestGetOrCreateBFFApp_RequiresOperatorRecoveryForAMissingSecret(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	id, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{}, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	for _, storedID := range []string{"", id} {
		_, secret, err := client.GetOrCreateBFFApp(t.Context(), "proj", BFFCredentials{ClientID: storedID}, bffRedirect, bffPostLogout, bffBackChan)
		if f.regenerated != 0 || secret != "" {
			t.Errorf("lookup with stored ID %q regenerated the existing app secret", storedID)
		}
		if err == nil || !strings.Contains(err.Error(), "recover") {
			t.Errorf("want an operator recovery error for stored ID %q, got %v", storedID, err)
		}
	}
}

// MayIssue is what an interrupted first run leaves behind: the app exists, and nobody received its
// secret. BeforeIssue runs before Zitadel hands out any secret, and its error stops the call.
func TestGetOrCreateBFFApp_IssuesASecretOnlyAfterBeforeIssue(t *testing.T) {
	f := newFakeApps()
	client := clientWithApps(f)
	refused := errors.New("the Secret cannot be written")
	calls := 0
	creds := BFFCredentials{BeforeIssue: func() error { calls++; return refused }}
	if _, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", creds, bffRedirect, bffPostLogout, bffBackChan); !errors.Is(err, refused) || len(f.apps) != 0 {
		t.Fatalf("an app was created without its marker (%d apps, error %v)", len(f.apps), err)
	}
	creds.BeforeIssue = func() error { calls++; return nil }
	id, _, err := client.GetOrCreateBFFApp(t.Context(), "proj", creds, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil {
		t.Fatal(err)
	}

	creds.MayIssue = true
	creds.BeforeIssue = func() error { calls++; return refused }
	if _, secret, err := client.GetOrCreateBFFApp(t.Context(), "proj", creds, bffRedirect, bffPostLogout, bffBackChan); !errors.Is(err, refused) || secret != "" || f.regenerated != 0 {
		t.Fatalf("a secret was issued although BeforeIssue failed: %v", err)
	}
	creds.BeforeIssue = func() error { calls++; return nil }
	gotID, secret, err := client.GetOrCreateBFFApp(t.Context(), "proj", creds, bffRedirect, bffPostLogout, bffBackChan)
	if err != nil || gotID != id || secret != "secret-regenerated" || f.regenerated != 1 {
		t.Fatalf("want one new secret for client %q, got client %q, %d secrets, error %v", id, gotID, f.regenerated, err)
	}
	creds.HaveSecret = true
	if _, secret, err := client.GetOrCreateBFFApp(t.Context(), "proj", creds, bffRedirect, bffPostLogout, bffBackChan); err != nil || secret != "" || calls != 4 {
		t.Fatalf("a stored secret must be kept, got %d calls of BeforeIssue and error %v", calls, err)
	}
}

// The public SPA client is deactivated, once, so nothing on the SPA's origin can redeem a code
// for tokens any more. A missing app is not an error.
func TestDeactivatePublicFrontendApp(t *testing.T) {
	f := newFakeApps()
	if err := clientWithApps(f).DeactivatePublicFrontendApp(t.Context(), "proj"); err != nil {
		t.Fatalf("with no public app: %v", err)
	}
	f.apps[frontendAppName] = &applicationV2.Application{
		ApplicationId: "app-public", Name: frontendAppName, State: applicationV2.ApplicationState_APPLICATION_STATE_ACTIVE,
	}
	for range 2 {
		if err := clientWithApps(f).DeactivatePublicFrontendApp(t.Context(), "proj"); err != nil {
			t.Fatalf("DeactivatePublicFrontendApp: %v", err)
		}
	}
	if !slices.Equal(f.deactivated, []string{"app-public"}) {
		t.Fatalf("want the public app deactivated exactly once, got %v", f.deactivated)
	}
}
