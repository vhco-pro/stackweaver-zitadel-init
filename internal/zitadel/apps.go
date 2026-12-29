// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	applicationV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/application/v2"
)

// Application names zitadel-init provisions in the Stackweaver project.
const (
	// frontendAppName is the SPA's public client (PKCE only). The backend-for-frontend sign-in
	// retires it: DeactivatePublicFrontendApp switches it off once the BFF client exists.
	frontendAppName = "IAC Platform Frontend"
	// bffAppName is the confidential client the API uses to complete browser sign-in.
	bffAppName = "Stackweaver BFF"
)

// frontendOIDCClientID reads the OIDC ClientId of an app, retrying while Zitadel's query
// projection catches up. On a cold instance GetApplication can fail (or return an OIDC config
// without ClientId) for several seconds after CreateApplication; returning the ApplicationId
// instead - the old fallback - stores a value that is not a valid OIDC client_id and breaks every
// browser login on a fresh install. Failing is safe:
// zitadel-init exits non-zero and is re-run.
func (c *Client) frontendOIDCClientID(ctx context.Context, appID string) (string, *applicationV2.OIDCConfiguration, error) {
	var lastErr error
	for attempt := range 30 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", nil, fmt.Errorf("resolving the OIDC client ID for app %s: %w", appID, ctx.Err())
			case <-time.After(2 * time.Second):
			}
		}
		getResp, err := c.applicationService.GetApplication(ctx, &applicationV2.GetApplicationRequest{
			ApplicationId: appID,
		})
		if err != nil {
			lastErr = err
			continue
		}
		if app := getResp.GetApplication(); app != nil {
			if oidcConfig := app.GetOidcConfiguration(); oidcConfig != nil {
				if clientID := oidcConfig.GetClientId(); clientID != "" {
					return clientID, oidcConfig, nil
				}
			}
		}
		lastErr = fmt.Errorf("OIDC configuration has no ClientId yet")
	}
	return "", nil, fmt.Errorf("resolving the OIDC client ID for app %s: %w", appID, lastErr)
}

// DefaultRedirectURIs returns the SPA's sign-in redirect and post-logout URIs: any extras from
// zitadel-init.yaml or the environment, and the dev Compose localhost origin when includeLocalhost
// is set. A deployment that names its own redirect (the Helm chart sets FRONTEND_REDIRECT_URI to
// the install's URL) gets no localhost entry, so its app is not put in development mode and
// accepts no localhost redirect.
func DefaultRedirectURIs(extraRedirectURIs, extraPostLogoutURIs []string, includeLocalhost bool) (redirectURIs, postLogoutURIs []string) {
	if includeLocalhost {
		redirectURIs = append(redirectURIs, "http://localhost:5173/auth/callback")
		postLogoutURIs = append(postLogoutURIs, "http://localhost:5173")
	}
	redirectURIs = append(redirectURIs, extraRedirectURIs...)
	postLogoutURIs = append(postLogoutURIs, extraPostLogoutURIs...)
	return redirectURIs, postLogoutURIs
}

// GetOrCreateAPIApp resolves the stored application ID when present. Without a stored ID,
// it finds the API app by name or creates it.
func (c *Client) GetOrCreateAPIApp(ctx context.Context, projectID, storedID string) (string, string, error) {
	if storedID != "" {
		resp, err := c.applicationService.GetApplication(ctx, &applicationV2.GetApplicationRequest{ApplicationId: storedID})
		if err != nil {
			return "", "", fmt.Errorf("resolving the stored API app %q: %w", storedID, err)
		}
		app := resp.GetApplication()
		if app.GetApplicationId() != storedID || app.GetProjectId() != projectID || app.GetApiConfiguration() == nil {
			return "", "", fmt.Errorf("resolving the stored API app %q: no matching API app in the project", storedID)
		}
		return storedID, "", nil
	}

	const name = "IAC Platform API"
	app, err := c.findApp(ctx, projectID, name)
	if err != nil {
		return "", "", err
	}
	if app != nil {
		appID := app.GetApplicationId()
		fmt.Printf("✅ Using existing API app: %s\n", appID)
		// Zitadel returns the secret only at creation. Keep the one already stored.
		return appID, "", nil
	}

	// Create new API app
	createResp, err := c.applicationService.CreateApplication(ctx, &applicationV2.CreateApplicationRequest{
		ProjectId: projectID,
		Name:      name,
		ApplicationType: &applicationV2.CreateApplicationRequest_ApiConfiguration{
			ApiConfiguration: &applicationV2.CreateAPIApplicationRequest{
				AuthMethodType: applicationV2.APIAuthMethodType_API_AUTH_METHOD_TYPE_BASIC,
			},
		},
	})
	if err != nil {
		return "", "", fmt.Errorf("creating the API app: %w", err)
	}

	appID := createResp.GetApplicationId()
	// Extract client secret from response if available
	var clientSecret string
	if apiResp := createResp.GetApiConfiguration(); apiResp != nil {
		clientSecret = apiResp.GetClientSecret()
	}
	fmt.Printf("✅ Created API app: %s\n", appID)
	return appID, clientSecret, nil
}

// findApp returns the application named name in the project, or nil when there is none.
func (c *Client) findApp(ctx context.Context, projectID, name string) (*applicationV2.Application, error) {
	apps, err := c.listProjectApps(ctx, projectID, &applicationV2.ApplicationSearchFilter{
		Filter: &applicationV2.ApplicationSearchFilter_NameFilter{NameFilter: &applicationV2.ApplicationNameFilter{Name: name}},
	})
	if err != nil {
		return nil, fmt.Errorf("listing applications named %q: %w", name, err)
	}
	if len(apps) > 0 {
		return apps[0], nil
	}
	return nil, nil
}

func (c *Client) listProjectApps(ctx context.Context, projectID string, filter *applicationV2.ApplicationSearchFilter) ([]*applicationV2.Application, error) {
	resp, err := c.applicationService.ListApplications(ctx, &applicationV2.ListApplicationsRequest{
		Filters: []*applicationV2.ApplicationSearchFilter{
			{Filter: &applicationV2.ApplicationSearchFilter_ProjectIdFilter{ProjectIdFilter: &applicationV2.ProjectIDFilter{ProjectId: projectID}}},
			filter,
		},
	})
	return resp.GetApplications(), err
}

func (c *Client) findBFFApp(ctx context.Context, projectID, storedID string) (*applicationV2.Application, error) {
	if storedID == "" {
		return c.findApp(ctx, projectID, bffAppName)
	}
	apps, err := c.listProjectApps(ctx, projectID, &applicationV2.ApplicationSearchFilter{
		Filter: &applicationV2.ApplicationSearchFilter_ClientIdFilter{ClientIdFilter: &applicationV2.ClientIDFilter{ClientId: storedID}},
	})
	if err != nil {
		return nil, fmt.Errorf("resolving the stored BFF client %q: %w", storedID, err)
	}
	if len(apps) != 1 || apps[0].GetProjectId() != projectID || apps[0].GetOidcConfiguration().GetClientId() != storedID {
		return nil, fmt.Errorf("resolving the stored BFF client %q: expected one matching OIDC app in the project", storedID)
	}
	return apps[0], nil
}

// usesPlainHTTP reports whether any URI is plain http, which Zitadel accepts only for an app in
// development mode (dev Compose on http://localhost).
func usesPlainHTTP(uris ...[]string) bool {
	for _, list := range uris {
		for _, u := range list {
			if strings.HasPrefix(u, "http://") {
				return true
			}
		}
	}
	return false
}

// BFFCredentials is what the caller has stored for the BFF app, and what it allows for its secret.
type BFFCredentials struct {
	// ClientID finds the app, also after a rename in the console. Empty looks it up by name.
	ClientID   string
	HaveSecret bool
	// MayIssue allows a new secret for an existing app whose secret is not stored. A new secret
	// invalidates the current one, so it is set only when nobody can be using that one.
	MayIssue bool
	// BeforeIssue runs right before Zitadel issues a secret, at creation too. Its error stops the call.
	BeforeIssue func() error
}

// GetOrCreateBFFApp finds or creates the confidential web application the API uses to complete
// browser sign-in (the backend-for-frontend), and returns its client id and, when Zitadel issued
// one, its secret.
//
// The app authenticates with a client secret (Basic), takes the authorization-code grant only
// (the BFF never requests offline_access, so it never holds a refresh token), issues JWT access
// tokens (so the sso_groups claim can be read at sign-in), asserts userinfo in the ID token (so
// the code-flow ID token carries email_verified), and names the API's back-channel logout URI.
//
// An error from updating an existing app comes with the client id, so the caller can still retire
// the public client.
func (c *Client) GetOrCreateBFFApp(ctx context.Context, projectID string, stored BFFCredentials, redirectURIs, postLogoutURIs []string, backChannelLogoutURI string) (clientID, clientSecret string, err error) {
	beforeIssue := func() error {
		if stored.BeforeIssue == nil {
			return nil
		}
		return stored.BeforeIssue()
	}
	app, err := c.findBFFApp(ctx, projectID, stored.ClientID)
	if err != nil {
		return "", "", err
	}

	if app == nil {
		if err := beforeIssue(); err != nil {
			return "", "", fmt.Errorf("creating the BFF app: %w", err)
		}
		createResp, err := c.applicationService.CreateApplication(ctx, &applicationV2.CreateApplicationRequest{
			ProjectId: projectID,
			Name:      bffAppName,
			ApplicationType: &applicationV2.CreateApplicationRequest_OidcConfiguration{
				OidcConfiguration: &applicationV2.CreateOIDCApplicationRequest{
					RedirectUris:             redirectURIs,
					PostLogoutRedirectUris:   postLogoutURIs,
					ResponseTypes:            []applicationV2.OIDCResponseType{applicationV2.OIDCResponseType_OIDC_RESPONSE_TYPE_CODE},
					GrantTypes:               []applicationV2.OIDCGrantType{applicationV2.OIDCGrantType_OIDC_GRANT_TYPE_AUTHORIZATION_CODE},
					ApplicationType:          applicationV2.OIDCApplicationType_OIDC_APP_TYPE_WEB,
					AuthMethodType:           applicationV2.OIDCAuthMethodType_OIDC_AUTH_METHOD_TYPE_BASIC,
					AccessTokenType:          applicationV2.OIDCTokenType_OIDC_TOKEN_TYPE_JWT,
					IdTokenUserinfoAssertion: true,
					BackChannelLogoutUri:     backChannelLogoutURI,
					DevelopmentMode:          usesPlainHTTP(redirectURIs, postLogoutURIs),
				},
			},
		})
		if err != nil {
			return "", "", fmt.Errorf("creating the BFF app: %w", err)
		}
		oidc := createResp.GetOidcConfiguration()
		clientID = oidc.GetClientId()
		if clientID == "" {
			if clientID, _, err = c.frontendOIDCClientID(ctx, createResp.GetApplicationId()); err != nil {
				return "", "", err
			}
		}
		fmt.Printf("✅ Created BFF app: %s (ClientId: %s)\n", createResp.GetApplicationId(), clientID)
		return clientID, oidc.GetClientSecret(), nil
	}

	appID := app.GetApplicationId()
	clientID, oidcConfig, err := c.frontendOIDCClientID(ctx, appID)
	if err != nil {
		return "", "", err
	}
	if stored.ClientID != "" && clientID != stored.ClientID {
		return "", "", fmt.Errorf("resolving the stored BFF client %q: the app now has a different client ID", stored.ClientID)
	}
	fmt.Printf("✅ Using existing BFF app: %s (ClientId: %s)\n", appID, clientID)

	if !stored.HaveSecret && !stored.MayIssue {
		return "", "", fmt.Errorf("resolving credentials for existing BFF app %q: recover the missing client secret with the API operator", clientID)
	}
	settingsErr := c.reconcileBFFApp(ctx, appID, projectID, oidcConfig, redirectURIs, postLogoutURIs, backChannelLogoutURI)
	if stored.HaveSecret {
		return clientID, "", settingsErr
	}

	if err := beforeIssue(); err != nil {
		return "", "", errors.Join(settingsErr, fmt.Errorf("issuing a client secret for the BFF app: %w", err))
	}
	resp, err := c.applicationService.GenerateClientSecret(ctx, &applicationV2.GenerateClientSecretRequest{
		ApplicationId: appID,
		ProjectId:     projectID,
	})
	if err != nil {
		return "", "", errors.Join(settingsErr, fmt.Errorf("issuing a client secret for the BFF app: %w", err))
	}
	fmt.Println("🔑 Issued a new BFF client secret (the previous one was never stored)")
	return clientID, resp.GetClientSecret(), settingsErr
}

// reconcileBFFApp brings an existing BFF app to the settings GetOrCreateBFFApp creates: missing
// redirect and post-logout URIs are added (existing ones are kept), and the authentication,
// grant, token and logout settings are set. It writes only when something differs.
//
// Zitadel replaces a submitted list and has no version check, so cfg must be read directly before
// this call; an address added in the console between that read and the write can be lost.
func (c *Client) reconcileBFFApp(ctx context.Context, appID, projectID string, cfg *applicationV2.OIDCConfiguration, redirectURIs, postLogoutURIs []string, backChannelLogoutURI string) error {
	mergedRedirect := slices.Clone(cfg.GetRedirectUris())
	for _, u := range redirectURIs {
		if !slices.Contains(mergedRedirect, u) {
			mergedRedirect = append(mergedRedirect, u)
		}
	}
	mergedPostLogout := slices.Clone(cfg.GetPostLogoutRedirectUris())
	for _, u := range postLogoutURIs {
		if !slices.Contains(mergedPostLogout, u) {
			mergedPostLogout = append(mergedPostLogout, u)
		}
	}
	codeOnly := []applicationV2.OIDCGrantType{applicationV2.OIDCGrantType_OIDC_GRANT_TYPE_AUTHORIZATION_CODE}
	// With no back-channel URI configured (the Compose example), leave the field out, so the one an
	// operator set in the console stays.
	var backChannel *string
	if backChannelLogoutURI != "" {
		backChannel = &backChannelLogoutURI
	}

	redirectChanged := len(mergedRedirect) != len(cfg.GetRedirectUris())
	postLogoutChanged := len(mergedPostLogout) != len(cfg.GetPostLogoutRedirectUris())
	upToDate := !redirectChanged && !postLogoutChanged &&
		cfg.GetIdTokenUserinfoAssertion() &&
		(backChannel == nil || cfg.GetBackChannelLogoutUri() == *backChannel) &&
		cfg.GetAuthMethodType() == applicationV2.OIDCAuthMethodType_OIDC_AUTH_METHOD_TYPE_BASIC &&
		slices.Equal(cfg.GetGrantTypes(), codeOnly) &&
		cfg.GetAccessTokenType() == applicationV2.OIDCTokenType_OIDC_TOKEN_TYPE_JWT
	if upToDate {
		fmt.Println("✅ BFF app settings are up to date")
		return nil
	}

	basic := applicationV2.OIDCAuthMethodType_OIDC_AUTH_METHOD_TYPE_BASIC
	jwt := applicationV2.OIDCTokenType_OIDC_TOKEN_TYPE_JWT
	userinfo := true
	var devMode *bool
	if redirectChanged || postLogoutChanged {
		devMode = new(usesPlainHTTP(mergedRedirect, mergedPostLogout))
	}
	// Omitted lists leave console edits made after our read intact.
	if !redirectChanged {
		mergedRedirect = nil
	}
	if !postLogoutChanged {
		mergedPostLogout = nil
	}
	_, err := c.applicationService.UpdateApplication(ctx, &applicationV2.UpdateApplicationRequest{
		ApplicationId: appID,
		ProjectId:     projectID,
		ApplicationType: &applicationV2.UpdateApplicationRequest_OidcConfiguration{
			OidcConfiguration: &applicationV2.UpdateOIDCApplicationConfigurationRequest{
				RedirectUris:             mergedRedirect,
				PostLogoutRedirectUris:   mergedPostLogout,
				GrantTypes:               codeOnly,
				AuthMethodType:           &basic,
				AccessTokenType:          &jwt,
				IdTokenUserinfoAssertion: &userinfo,
				BackChannelLogoutUri:     backChannel,
				DevelopmentMode:          devMode,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("updating the BFF app: %w", err)
	}
	fmt.Println("🔄 Updated BFF app settings")
	return nil
}

// EnsureBFFBackChannelLogout gives the existing BFF app the back-channel logout URI, through the
// same merge reconcileBFFApp applies on every run: redirect URIs are kept and nothing is written
// when the app already has it. It is the api-urls run's half of a fresh Compose install, where the
// first run creates the app without the URI because Zitadel cannot yet resolve the api host.
func (c *Client) EnsureBFFBackChannelLogout(projectID, backChannelLogoutURI string) error {
	ctx := c.ctx
	app, err := c.findApp(ctx, projectID, bffAppName)
	if err != nil {
		return err
	}
	if app == nil {
		return fmt.Errorf("the %q app does not exist; zitadel-init creates it, so run zitadel-init first", bffAppName)
	}
	_, cfg, err := c.frontendOIDCClientID(ctx, app.GetApplicationId())
	if err != nil {
		return err
	}
	return c.reconcileBFFApp(ctx, app.GetApplicationId(), projectID, cfg, nil, nil, backChannelLogoutURI)
}

// DeactivatePublicFrontendApp switches off the SPA's public client once the BFF client exists, so
// no path on the SPA's origin can redeem an authorization code for tokens. A missing or already
// inactive app is left as it is.
func (c *Client) DeactivatePublicFrontendApp(ctx context.Context, projectID string) error {
	app, err := c.findApp(ctx, projectID, frontendAppName)
	if err != nil {
		return err
	}
	if app == nil || app.GetState() != applicationV2.ApplicationState_APPLICATION_STATE_ACTIVE {
		return nil
	}
	if _, err := c.applicationService.DeactivateApplication(ctx, &applicationV2.DeactivateApplicationRequest{
		ApplicationId: app.GetApplicationId(),
		ProjectId:     projectID,
	}); err != nil {
		return fmt.Errorf("deactivating the public frontend app: %w", err)
	}
	fmt.Println("🔒 Deactivated the public frontend app (sign-in now goes through the BFF client)")
	return nil
}
