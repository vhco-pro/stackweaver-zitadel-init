// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/output"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/zitadel"
)

func loadAppRedirects(projectRoot string) ([]string, []string) {
	var redirectURIs, postLogoutURIs []string
	if cfg := config.LoadZitadelInitConfig(projectRoot); cfg != nil {
		redirectURIs = cfg.FrontendRedirectURIs
		postLogoutURIs = cfg.FrontendPostLogoutRedirectURIs
	}
	redirect := os.Getenv("FRONTEND_REDIRECT_URI")
	if redirect != "" {
		redirectURIs = append(redirectURIs, redirect)
	}
	if logout := os.Getenv("FRONTEND_POST_LOGOUT_URI"); logout != "" {
		postLogoutURIs = append(postLogoutURIs, logout)
	}
	return zitadel.DefaultRedirectURIs(redirectURIs, postLogoutURIs, redirect == "")
}

type applicationClient interface {
	GetOrCreateAPIApp(context.Context, string, string) (string, string, error)
	GetOrCreateBFFApp(context.Context, string, zitadel.BFFCredentials, []string, []string, string) (string, string, error)
	DeactivatePublicFrontendApp(context.Context, string) error
}

type appReconciler struct {
	projectRoot, projectID string
	store                  rotation.Store
	writeSecret            output.SecretUpdater

	// Zitadel returns a newly issued secret only once. Retain it with the original
	// credential snapshot until it is published or superseded.
	observedApps     map[string]string
	apiID, apiSecret string
	bff              output.BFFClient

	// What startup issued besides the app credentials, kept for the same retry.
	login   output.LoginToken
	webhook zitadel.WebhookKeys
}

func readAppCredentials(store rotation.Store) (map[string]string, error) {
	stored, _, err := store.Read()
	if err != nil {
		return nil, fmt.Errorf("reading the stored app credentials: %w", err)
	}
	apiID, apiSecret := output.APIIDKey(), output.APISecretKey()
	bffID, bffSecret := output.BFFIDKey(), output.BFFSecretKey()
	return map[string]string{
		apiID: stored[apiID], apiSecret: stored[apiSecret],
		bffID: stored[bffID], bffSecret: stored[bffSecret],
		output.BFFIssueKey: stored[output.BFFIssueKey],
	}, nil
}

func (a *appReconciler) reconcile(ctx context.Context, client rotationClient) error {
	if err := a.flush(); err != nil {
		return err
	}
	appErr := a.provision(ctx, client)
	bffReady := a.bff.ClientID != ""
	if err := a.flush(); err != nil {
		return errors.Join(appErr, err)
	}
	if bffReady {
		return errors.Join(appErr, client.DeactivatePublicFrontendApp(ctx, a.projectID))
	}
	return appErr
}

// provision resolves the apps independently. A lookup failure leaves that app's credentials
// empty so the caller can still publish credentials returned for the other app.
func (a *appReconciler) provision(ctx context.Context, client applicationClient) error {
	stored, err := readAppCredentials(a.store)
	if err != nil {
		return err
	}
	a.observedApps = stored
	var apiErr error
	apiID, apiSecret := stored[output.APIIDKey()], stored[output.APISecretKey()]
	if apiID == "" && apiSecret != "" {
		apiErr = errors.New("resolving the stored API app: the Secret has a client secret without an ID")
	} else {
		a.apiID, a.apiSecret, apiErr = client.GetOrCreateAPIApp(ctx, a.projectID, apiID)
	}
	bffID, bffSecret := stored[output.BFFIDKey()], stored[output.BFFSecretKey()]
	if bffID == "" && bffSecret != "" {
		return errors.Join(apiErr, errors.New("resolving the stored BFF app: the Secret has a client secret without an ID"))
	}
	redirects, postLogout := loadAppRedirects(a.projectRoot)
	id, secret, bffErr := client.GetOrCreateBFFApp(ctx, a.projectID, a.bffCredentials(),
		redirects, postLogout, loadAPIURLs(os.Getenv).backChannelLogout)
	a.bff = output.BFFClient{ClientID: id, ClientSecret: secret}
	return errors.Join(apiErr, bffErr)
}

// bffCredentials describes the observed BFF credentials. Only the marker of an unfinished issue
// allows a new secret for an existing app: without it the stored secret was lost some other way,
// and an operator may be restoring it.
func (a *appReconciler) bffCredentials() zitadel.BFFCredentials {
	observed := a.observedApps
	return zitadel.BFFCredentials{
		ClientID:    observed[output.BFFIDKey()],
		HaveSecret:  observed[output.BFFSecretKey()] != "",
		MayIssue:    observed[output.BFFIssueKey] == output.BFFIssuePending,
		BeforeIssue: func() error { return output.MarkBFFIssuePending(a.writeSecret, observed) },
	}
}

// flush stores what Zitadel issued. After a failed write the values stay in memory, so the next
// call tries again.
func (a *appReconciler) flush() error {
	if a.apiID == "" && a.bff.ClientID == "" && a.login.Token == "" && a.webhook.IDPSync == "" && a.webhook.ComplementToken == "" {
		return nil
	}
	if err := output.WriteKubernetesSecret(a.writeSecret, a.apiID, a.apiSecret, a.login, a.webhook.IDPSync, a.webhook.ComplementToken, a.bff, a.observedApps); err != nil {
		return err
	}
	a.apiID, a.apiSecret, a.bff = "", "", output.BFFClient{}
	a.login, a.webhook = output.LoginToken{}, zitadel.WebhookKeys{}
	a.observedApps = nil
	return nil
}
