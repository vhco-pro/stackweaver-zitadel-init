// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/k8s"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/output"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/zitadel"
)

// rotationInterval is the wait after a successful token check.
const rotationInterval = 6 * time.Hour

// secretStore is the Zitadel Secret as a rotation.Store.
type secretStore struct {
	kc              *k8s.Client
	name, namespace string
}

func (s secretStore) Read() (map[string]string, string, error) {
	return s.kc.ReadSecretVersioned(s.name, s.namespace)
}

func (s secretStore) WriteIfUnchanged(version string, data map[string]string) (bool, error) {
	conflict, err := s.kc.PatchSecretIfUnchanged(s.name, s.namespace, version, data)
	if errors.Is(err, k8s.ErrSecretPatchRejected) {
		return false, fmt.Errorf("writing the token Secret: %w (%w)", rotation.ErrWriteRejected, err)
	}
	return conflict, err
}

// tokenRotator rotates the admin PAT and the login service PAT kept in the Zitadel Secret (#1205).
type tokenRotator struct {
	kc        *k8s.Client
	store     rotation.Store
	newClient func(string) (rotationClient, error)
	now       func() time.Time
}

func newTokenRotator(kc *k8s.Client, internalAddr, domain string) tokenRotator {
	return tokenRotator{
		kc:    kc,
		store: secretStore{kc: kc, name: os.Getenv("K8S_SECRET_NAME"), namespace: k8s.SecretNamespace()},
		newClient: func(token string) (rotationClient, error) {
			return zitadel.NewClient(token, internalAddr, domain)
		},
		now: time.Now,
	}
}

// adoptStoredAdmin switches to the admin PAT the Zitadel Secret holds when it differs from
// token, after checking that it authenticates; another rotator may have replaced it.
func (r tokenRotator) adoptStoredAdmin(ctx context.Context, client rotationClient, token string) (rotationClient, string) {
	data, _, err := r.store.Read()
	if err != nil {
		return client, token
	}
	stored := data[config.EnvOrDefault("K8S_KEY_ADMIN_PAT", "admin-pat")]
	if stored == "" || stored == token {
		return client, token
	}
	next, err := r.newClient(stored)
	if err != nil {
		return client, token
	}
	if _, err := next.MyUserID(ctx); err != nil {
		_ = next.Close()
		fmt.Printf("⚠️  The admin PAT in the Secret does not authenticate yet (%v); keeping the current one\n", err)
		return client, token
	}
	_ = client.Close()
	fmt.Println("ℹ️  Using the admin PAT stored in the Secret")
	return next, stored
}

// rotate checks both tokens with client, authenticated by the admin PAT token, and returns the
// client and token to use from now on. The API rolls to the new credentials revision to read a
// replaced login service PAT at startup. A replaced token stays valid until its own
// expiry. A failure of one token does not stop the other.
func (r tokenRotator) rotate(ctx context.Context, client rotationClient, token string) (rotationClient, string, error) {
	client, token, adminErr := r.rotateAdmin(ctx, client, token)

	loginCtx, cancelLogin := context.WithTimeout(ctx, tokenCheckTimeout)
	defer cancelLogin()
	return client, token, errors.Join(adminErr, r.rotateLogin(loginCtx, client))
}

const tokenCheckTimeout = 2 * time.Minute

func (r tokenRotator) rotateAdmin(ctx context.Context, client rotationClient, token string) (rotationClient, string, error) {
	checkCtx, cancelCheck := context.WithTimeout(ctx, tokenCheckTimeout)
	defer cancelCheck()
	client, token = r.adoptStoredAdmin(checkCtx, client, token)
	adminID, err := client.MyUserID(checkCtx)
	if err != nil {
		return client, token, err
	}
	admin := adminRotationSpec(adminID)
	data, _, err := r.store.Read()
	if err != nil {
		return client, token, err
	}
	marker := data[rotation.BootstrapIDKey]
	switch {
	case marker == rotation.BootstrapPending && data[admin.IDKey] == "":
		if data[admin.TokenKey] != token {
			return client, token, fmt.Errorf("exchanging the bootstrap %s: waiting for the stored token", admin.Name)
		}
		err = rotation.ResumeBootstrap(checkCtx, r.now(), client, r.store, admin, token)
	default:
		_, err = rotation.Rotate(checkCtx, r.now(), client, r.store, admin)
	}
	if err == nil {
		client, token = r.adoptStoredAdmin(checkCtx, client, token)
	}
	if marker == "" {
		return client, token, err
	}
	retireCtx, cancelRetire := context.WithTimeout(ctx, tokenCheckTimeout)
	defer cancelRetire()
	return client, token, errors.Join(err, rotation.RetireBootstrap(retireCtx, client, r.store, admin, token))
}

func (r tokenRotator) rotateLogin(ctx context.Context, client rotationClient) error {
	loginID, err := client.LoginServiceUserID(ctx)
	if err != nil || loginID == "" {
		return err
	}
	rotated, err := rotation.Rotate(ctx, r.now(), client, r.store, rotation.Spec{
		Name: "login service PAT", UserID: loginID,
		TokenKey:    output.LoginTokenKey(),
		IDKey:       output.LoginTokenIDKey(),
		RevisionKey: output.RevisionKey(),
	})
	if err != nil || !rotated {
		return err
	}
	fmt.Println("--- Rolling the API to the new login service PAT ---")
	return r.finishCredentialHandoff(client, r.now().Add(30*time.Second))
}

// handoffInterval is how often the sidecar reconciles apps and finishes pending credential handoffs.
const handoffInterval = 5 * time.Minute

// rotateForever checks tokens on their own schedule and reconciles apps before each credential handoff.
func (r tokenRotator) rotateForever(ctx context.Context, client rotationClient, token string, reconcileApps func(context.Context, rotationClient) error) {
	defer func() { _ = client.Close() }()
	var lastRotation time.Time
	for {
		if err := r.checkRotation(&lastRotation, func() error {
			var err error
			client, token, err = r.rotate(ctx, client, token)
			return err
		}); err != nil {
			r.reportRotationFailure(err)
		}
		appCtx, cancelApps := context.WithTimeout(ctx, 2*time.Minute)
		appErr := reconcileApps(appCtx, client)
		cancelApps()
		if appErr != nil {
			fmt.Printf("❌ ERROR: Reconciling Zitadel apps: %v. Retrying in %s.\n", appErr, handoffInterval)
		}
		if err := r.finishCredentialHandoff(client, r.now().Add(30*time.Second)); err != nil {
			fmt.Printf("⚠️  Credential handoff: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(handoffInterval):
		}
	}
}

func (r tokenRotator) checkRotation(lastSuccess *time.Time, check func() error) error {
	if !lastSuccess.IsZero() && r.now().Sub(*lastSuccess) < rotationInterval {
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	*lastSuccess = r.now()
	return nil
}

const adminPATRecoveryAction = "Keep the Zitadel Secret and its master key. Create a new personal access token for " +
	"the IAM_OWNER machine user in the Zitadel console. Store it in the Secret's configured admin PAT key " +
	"(admin-pat by default), set admin-pat-id to an empty string, and restart the Zitadel pod."

// rotationFailureAction tells an operator what to do about a failed rotation.
const rotationFailureAction = "Check this sidecar's log for the cause, such as Zitadel or the Kubernetes API being " +
	"unreachable. The current tokens keep working until they expire; a token is due 30 days before its expiry, " +
	"so there is time to fix the cause. If the admin PAT has expired, recover it in place. " + adminPATRecoveryAction

// reportRotationFailure makes a failed rotation loud: an error line in the log on every attempt and
// a Warning Event on the Zitadel pod, which `kubectl describe pod` and `kubectl get events` show.
// It does not fail the pod's probes: the sidecar shares the pod with Zitadel, so a failing probe
// would take sign-in down while the current tokens still work.
func (r tokenRotator) reportRotationFailure(err error) {
	msg := fmt.Sprintf("Rotating Zitadel tokens: %v. Retrying in %s. %s", err, handoffInterval, rotationFailureAction)
	fmt.Printf("❌ ERROR: %s\n", msg)
	pod := os.Getenv("K8S_POD_NAME")
	if pod == "" {
		return
	}
	if werr := r.kc.WarnPod(k8s.SecretNamespace(), pod, os.Getenv("K8S_POD_UID"), "TokenRotationFailed", msg); werr != nil {
		fmt.Printf("❌ ERROR: recording the TokenRotationFailed event: %v\n", werr)
	}
}

// finishCredentialHandoff rolls the API to the current Secret revision once Zitadel resolves
// the BFF app. It rechecks the revision before patching.
func (r tokenRotator) finishCredentialHandoff(client rotationClient, deadline time.Time) error {
	data, _, err := r.store.Read()
	if err != nil {
		return err
	}
	rev := data[output.RevisionKey()]
	if rev == "" {
		return nil
	}
	bffID := data[config.EnvOrDefault("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")]
	return k8s.ConsumersAtRevision(r.kc, k8s.SecretNamespace(), rev, func() bool {
		if bffID == "" {
			return true
		}
		left := time.Until(deadline)
		return left > 0 && client.WaitForOIDCProjection(bffID, left)
	}, func() bool {
		stored, _, err := r.store.Read()
		return err == nil && stored[output.RevisionKey()] == rev
	})
}

func adminRotationSpec(userID string) rotation.Spec {
	return rotation.Spec{
		Name: "admin PAT", UserID: userID,
		TokenKey: config.EnvOrDefault("K8S_KEY_ADMIN_PAT", "admin-pat"), IDKey: output.AdminPATIDKey(),
	}
}

type rotationClient interface {
	bootstrapClient
	applicationClient
	LoginServiceUserID(context.Context) (string, error)
	WaitForOIDCProjection(string, time.Duration) bool
	Close() error
}

type bootstrapClient interface {
	rotation.Tokens
	MyUserID(context.Context) (string, error)
}

// storeFirstBootPAT exchanges the FirstInstance PAT after provisioning stores the app credentials.
// If the exchange is interrupted, the reconcile Job can use the bootstrap PAT while the
// sidecar retries the exchange.
func (r tokenRotator) storeFirstBootPAT(client bootstrapClient, bootstrap, stale string) error {
	ctx, cancel := context.WithTimeout(context.Background(), tokenCheckTimeout)
	defer cancel()
	adminID, err := client.MyUserID(ctx)
	spec := adminRotationSpec(adminID)
	if err == nil {
		err = rotation.ReplaceBootstrap(ctx, r.now(), client, r.store, spec, stale)
	}
	if err == nil {
		return nil
	}
	r.reportRotationFailure(err)

	data, version, err := r.store.Read()
	if err != nil {
		return fmt.Errorf("reading the Secret for the bootstrap %s: %w", spec.Name, err)
	}
	if token := data[spec.TokenKey]; token != "" && token != stale {
		return nil
	}
	conflict, err := r.store.WriteIfUnchanged(version, map[string]string{
		spec.TokenKey: bootstrap, spec.IDKey: "", rotation.BootstrapIDKey: rotation.BootstrapPending,
	})
	if err != nil {
		return fmt.Errorf("storing the bootstrap %s: %w", spec.Name, err)
	}
	if conflict {
		return fmt.Errorf("storing the bootstrap %s: the Secret changed meanwhile", spec.Name)
	}
	return nil
}
