// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/export"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/k8s"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/output"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/zitadel"
)

const rejectedAdminPATMessage = "❌ Zitadel rejected the stored admin PAT and no bootstrap PAT file appeared.\n" +
	"   " + adminPATRecoveryAction

const missingAdminPATMessage = "❌ No admin PAT found in the Zitadel Secret or bootstrap PAT file.\n" +
	"   On a first install, check the Zitadel logs for bootstrap errors.\n" +
	"   For an existing instance, recover the admin PAT. " + adminPATRecoveryAction

func main() {
	// The Compose step that hands out the secret files (export_cmd.go). It must stay root, so it
	// comes before the change of user below.
	if handled, code := exportSecrets(os.Args, os.Getenv, export.Run, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// The Helm reconcile Job (#829 D9) applies only the identity-mail settings and exits.
	if reconcileOnly(os.Getenv) {
		runReconcileOnly()
		return
	}
	if denyListOnly(os.Getenv) {
		runDenyList()
		return
	}
	// The Compose one-shot that registers the URLs naming the API once it is healthy (apiurls.go).
	if apiURLsOnly(os.Getenv) {
		runAPIURLs()
		return
	}

	patPath := os.Getenv("ZITADEL_PAT_PATH")
	if patPath == "" {
		patPath = "/pat/admin.pat"
	}

	projectRoot := os.Getenv("PROJECT_ROOT")
	if projectRoot == "" {
		projectRoot = "/config"
	}

	// Compose starts this run as root; it continues as the owner of the directory its env file
	// lives in, before it opens any file, so what it writes there belongs to that owner.
	if !k8s.IsRunning() {
		uid, err := dropToEnvDirOwner(output.ComposeEnvPath(projectRoot, os.Getenv), processIdentity)
		if err != nil {
			fmt.Printf("❌ %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("ℹ️  Writing .env as user %d\n", uid)
	}

	fmt.Println("==========================================")
	fmt.Println("Zitadel Initialization (v2 gRPC)")
	fmt.Println("==========================================")
	fmt.Println()

	internalAddr := os.Getenv("ZITADEL_INTERNAL_ADDR")
	if internalAddr == "" {
		internalAddr = "internal-zitadel:8080"
	}

	// ZITADEL_DOMAIN must match Zitadel's ExternalDomain so the gRPC :authority
	// header resolves to the correct instance. Defaults to "localhost" for Docker Compose.
	domain := os.Getenv("ZITADEL_DOMAIN")

	// Acquire an admin PAT. In Kubernetes the sidecar shares an emptyDir with
	// the main Zitadel container. Zitadel writes the PAT file only during
	// FirstInstance (fresh DB). On pod restarts with an existing DB, the
	// emptyDir is empty and the PAT file never appears. To handle this:
	//
	//   1. ZITADEL_PAT env var (highest priority, always works)
	//   2. K8s Secret (fastest, check before waiting for file)
	//   3. PAT file from emptyDir (first boot, Zitadel writes it)
	//
	// After a successful file-based read, the PAT is also persisted into the
	// K8s Secret so future pod restarts can use source (2).
	var accessToken string
	var kc *k8s.Client   // lazily created, reused later for secret writes
	var patFromFile bool // track source so we know whether to store it
	var stalePAT string  // Stored PAT replaced by the one from FirstInstance.

	if patFromEnv := os.Getenv("ZITADEL_PAT"); patFromEnv != "" {
		accessToken = patFromEnv
		fmt.Println("✅ Using PAT from environment variable")
	} else if k8s.IsRunning() {
		// K8s sidecar mode: wait for Zitadel first.
		if err := zitadel.WaitForReady(internalAddr); err != nil {
			fmt.Printf("❌ Zitadel not ready: %v\n", err)
			os.Exit(1)
		}

		// Check K8s Secret FIRST, on pod restarts with existing DB, this is
		// instant and avoids wasting 30s waiting for a PAT file that will never
		// appear (Zitadel only writes it during FirstInstance).
		var k8sErr error
		kc, k8sErr = k8s.NewClient()
		if k8sErr != nil {
			fmt.Printf("❌ Failed to create K8s client: %v\n", k8sErr)
			os.Exit(1)
		}
		secretName := os.Getenv("K8S_SECRET_NAME")
		namespace := k8s.SecretNamespace()
		adminPATKey := config.EnvOrDefault("K8S_KEY_ADMIN_PAT", "admin-pat")
		storedPAT, err := kc.ReadSecretKey(secretName, namespace, adminPATKey)
		if err != nil {
			fmt.Printf("❌ Reading the stored admin PAT: %v\n", err)
			os.Exit(1)
		}

		if storedPAT != "" {
			fmt.Println("ℹ️  Validating stored admin PAT...")
			if zitadel.ValidateStoredPAT(storedPAT, internalAddr, domain) {
				accessToken = storedPAT
				fmt.Println("✅ Using admin PAT from K8s Secret")
			} else {
				stalePAT = storedPAT
				// A fresh database may have written a replacement PAT during FirstInstance.
				fmt.Println("ℹ️  Zitadel rejected the stored admin PAT. Waiting for the bootstrap PAT file...")
				pat, err := zitadel.WaitForPATWithTimeout(patPath, 5*time.Minute)
				if err != nil {
					fmt.Println(rejectedAdminPATMessage)
					os.Exit(1)
				}
				accessToken = pat
				patFromFile = true
				fmt.Println("✅ Using the bootstrap PAT from file")
			}
		} else {
			// No PAT in secret, this is either a first install (PAT file will
			// appear during FirstInstance) or the secret was never populated.
			// Wait for the PAT file with a generous timeout.
			fmt.Println("ℹ️  No admin PAT in K8s Secret, waiting for PAT file (first boot)...")
			pat, err := zitadel.WaitForPATWithTimeout(patPath, 5*time.Minute)
			if err != nil {
				fmt.Println(missingAdminPATMessage)
				os.Exit(1)
			}
			accessToken = pat
			patFromFile = true
			fmt.Println("✅ Using PAT from file (first boot)")
		}
	} else {
		// Docker Compose mode: wait the full duration for the PAT file.
		pat, err := zitadel.WaitForPAT(patPath)
		if err != nil {
			fmt.Printf("❌ PAT not found: %v\n", err)
			fmt.Println()
			fmt.Println("Please provide ZITADEL_PAT environment variable or ensure PAT file exists at:", patPath)
			os.Exit(1)
		}
		accessToken = pat
		patFromFile = true
		fmt.Println("✅ Using PAT from file")
	}

	// Wait for Zitadel gRPC to be ready (may already be done in K8s path above).
	if !k8s.IsRunning() {
		if err := zitadel.WaitForReady(internalAddr); err != nil {
			fmt.Printf("❌ Zitadel not ready: %v\n", err)
			os.Exit(1)
		}
	}

	// Create client - domain sets the gRPC :authority header to match Zitadel's ExternalDomain
	client, err := zitadel.NewClient(accessToken, internalAddr, domain)
	if err != nil {
		fmt.Printf("❌ Failed to create Zitadel client: %v\n", err)
		os.Exit(1)
	}

	// Create or get organization
	orgID, err := client.GetOrCreateOrg("IAC Platform")
	if err != nil {
		fmt.Printf("❌ Failed to get/create org: %v\n", err)
		os.Exit(1)
	}

	// Create or get project
	projectID, err := client.GetOrCreateProject(orgID, "IAC Platform Project")
	if err != nil {
		fmt.Printf("❌ Failed to get/create project: %v\n", err)
		os.Exit(1)
	}

	// The settings that name the API. On a fresh Compose install the api host does not resolve
	// yet, so they wait for the api-urls run (see apiurls.go).
	apiURLSettings := loadAPIURLs(os.Getenv)
	bffBackChannelURI, actionsOptions := apiURLSettings.firstRun(k8s.IsRunning(), internalAddr, lookupHost)
	if bffBackChannelURI != apiURLSettings.backChannelLogout || actionsOptions.PendingBase != "" {
		fmt.Println("ℹ️  The api host does not resolve yet (a fresh install): the BFF back-channel logout URI and the Actions")
		fmt.Println("   target addresses are registered by the api-urls run (zitadel-api-urls) once the API is healthy")
	}

	// In Compose every value is recorded in the env file the moment Zitadel returns it, so a run
	// that stops later keeps the secrets Zitadel hands out only once. Kubernetes writes its Secret
	// at the end, as before.
	envPath := output.ComposeEnvPath(projectRoot, os.Getenv)
	record := func(values [][2]string) error {
		if k8s.IsRunning() {
			return nil
		}
		return output.UpdateComposeEnv(envPath, values)
	}

	var (
		apiClientID, apiClientSecret   string
		bff                            output.BFFClient
		loginUserID, loginServiceToken string
		loginTokenID, previousLoginID  string
		webhookKeys                    zitadel.WebhookKeys
		apps                           *appReconciler // Kubernetes only: startup and the loop share it
	)
	ensureKubernetesClient := func() error {
		if kc != nil {
			return nil
		}
		var err error
		if kc, err = k8s.NewClient(); err != nil {
			return fmt.Errorf("creating the Kubernetes client: %w", err)
		}
		return nil
	}
	var steps []provisionStep
	if k8s.IsRunning() {
		if err := ensureKubernetesClient(); err != nil {
			fmt.Printf("❌ %v\n", err)
			os.Exit(1)
		}
		store := secretStore{kc: kc, name: os.Getenv("K8S_SECRET_NAME"), namespace: k8s.SecretNamespace()}
		apps = &appReconciler{projectRoot: projectRoot, projectID: projectID, store: store, writeSecret: kc}
		// The sidecar shares the Zitadel pod. Keep it running on an app error so other
		// provisioning can finish and the periodic check can retry the failed app.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		err := apps.provision(ctx, client)
		cancel()
		if err != nil {
			fmt.Printf("⚠️  Reconciling Zitadel apps: %v\n", err)
		}
		apiClientID, bff = apps.apiID, apps.bff
	} else {
		steps = []provisionStep{
			{"API app", func() ([][2]string, error) {
				var err error
				apiClientID, apiClientSecret, err = client.GetOrCreateAPIApp(context.Background(), projectID, "")
				return [][2]string{{"ZITADEL_API_CLIENT_ID", apiClientID}, {"ZITADEL_API_CLIENT_SECRET", apiClientSecret}}, err
			}},
			{"BFF app", func() ([][2]string, error) {
				redirectURIs, postLogoutURIs := loadAppRedirects(projectRoot)
				// The env file this run writes is the only consumer's copy, so a secret missing
				// from it can be issued again.
				stored := zitadel.BFFCredentials{HaveSecret: output.HasStoredComposeBFFSecret(envPath), MayIssue: true}
				id, secret, err := client.GetOrCreateBFFApp(context.Background(), projectID, stored, redirectURIs, postLogoutURIs, bffBackChannelURI)
				bff = output.BFFClient{ClientID: id, ClientSecret: secret}
				return [][2]string{{"ZITADEL_BFF_CLIENT_ID", id}, {"ZITADEL_BFF_CLIENT_SECRET", secret}}, err
			}},
			{"public frontend app", func() ([][2]string, error) {
				return nil, client.DeactivatePublicFrontendApp(context.Background(), projectID)
			}},
		}
	}
	steps = append(steps, []provisionStep{
		// The login service user and its PAT for the Login v2 UI.
		{"login service user", func() ([][2]string, error) {
			lifetime := 5 * 365 * 24 * time.Hour
			var err error
			if k8s.IsRunning() {
				lifetime = rotation.Lifetime
				if err := ensureKubernetesClient(); err != nil {
					return nil, err
				}
				previousLoginID, err = kc.ReadSecretKey(os.Getenv("K8S_SECRET_NAME"), k8s.SecretNamespace(), output.LoginTokenIDKey())
				if err != nil {
					return nil, fmt.Errorf("reading the stored login service PAT ID: %w", err)
				}
			}
			loginUserID, loginServiceToken, loginTokenID, err = client.EnsureLoginServiceUser(lifetime)
			if err == nil {
				fmt.Printf("✅ Login service user ready: %s\n", loginUserID)
			}
			return [][2]string{{"ZITADEL_LOGIN_SERVICE_USER_ID", loginUserID}, {"ZITADEL_LOGIN_SERVICE_USER_TOKEN", loginServiceToken}}, err
		}},
		// The Login V2 BaseURI points at the Stackweaver SPA /login routes. The ConfigMap's
		// DefaultInstance.Features.LoginV2.BaseURI in zitadel-defaults.yaml only applies on first
		// Zitadel init and uses the internal service name (not browser-reachable). This call updates
		// the database via the Feature API on every zitadel-init run, so the URL stays correct after
		// domain changes. Defaults to the local compose frontend at localhost:5173/login; Helm
		// overrides via LOGIN_UI_BASE_URL.
		{"Login V2 BaseURI", func() ([][2]string, error) {
			loginUIBaseURL := os.Getenv("LOGIN_UI_BASE_URL")
			if loginUIBaseURL == "" {
				loginUIBaseURL = "http://localhost:5173/login"
			}
			if err := client.EnsureLoginV2BaseURI(loginUIBaseURL); err != nil {
				fmt.Printf("⚠️  Warning: could not set Login V2 BaseURI: %v\n", err)
			}
			return nil, nil
		}},
		// Trusted + custom domains so Zitadel is reachable on both ExternalDomain and localhost.
		// Sources: env ZITADEL_CUSTOM_DOMAINS (comma-separated) or deploy/zitadel-init.yaml
		// (custom_domains). When ExternalDomain != localhost, "localhost" is automatically added so
		// internal services can still reach Zitadel without going through the external domain.
		{"trusted domains", func() ([][2]string, error) {
			domains := config.LoadCustomDomainsConfig(projectRoot)
			zitadelDefaults := config.LoadZitadelDefaults(projectRoot)
			if zitadelDefaults.ExternalDomain != "localhost" && zitadelDefaults.ExternalDomain != "" && !slices.Contains(domains, "localhost") {
				domains = append(domains, "localhost")
				fmt.Printf("ℹ️  ExternalDomain is %q, auto-adding localhost as custom domain for internal access\n", zitadelDefaults.ExternalDomain)
			}
			if len(domains) == 0 {
				fmt.Println("ℹ️  No custom domains configured (set custom_domains in zitadel-init.yaml or ZITADEL_CUSTOM_DOMAINS)")
				return nil, nil
			}
			fmt.Println()
			fmt.Println("--- Ensuring trusted domains ---")
			return nil, client.EnsureTrustedDomains(domains)
		}},
		// External identity providers (Azure AD, Generic OIDC), only when their variables are set.
		{"identity providers", func() ([][2]string, error) {
			return nil, client.ConfigureIdentityProviders()
		}},
		// Zitadel Actions V2 for SSO group claim passthrough: external webhooks instead of embedded
		// JavaScript (V1 doesn't work with Login V2), only when an external IdP is set up.
		{"Zitadel Actions", func() ([][2]string, error) {
			// A target whose signing key is no longer stored gets it back here; without the key the
			// API refuses every call of that webhook.
			var err error
			if k8s.IsRunning() {
				if err = ensureKubernetesClient(); err != nil {
					return nil, err
				}
				actionsOptions.APIAdvice = "This run restarts the API once the key is stored"
				actionsOptions.IDPSyncKeyMissing, actionsOptions.ComplementTokenKeyMissing, err = output.MissingKubernetesWebhookKeys(kc)
			} else {
				actionsOptions.APIAdvice = output.ComposeRecreateAPIMessage()
				actionsOptions.IDPSyncKeyMissing, actionsOptions.ComplementTokenKeyMissing, err = output.MissingComposeWebhookKeys(envPath)
			}
			if err != nil {
				return nil, fmt.Errorf("looking for the stored webhook signing keys: %w", err)
			}
			webhookKeys, err = client.ConfigureActions(actionsOptions)
			return [][2]string{{"ZITADEL_WEBHOOK_IDP_SYNC_KEY", webhookKeys.IDPSync}, {"ZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY", webhookKeys.ComplementToken}}, err
		}},
	}...)
	// Identity mail (#829): in Compose this container is separate from Zitadel, so a failure here
	// stops the run loudly. In Kubernetes the Helm reconcile Job owns these steps, because a crash
	// loop in this sidecar would take the whole Zitadel pod, and every login, down with it.
	if !k8s.IsRunning() {
		steps = append(steps,
			provisionStep{"identity mail", func() ([][2]string, error) {
				return nil, reconcileIdentityMail(context.Background(), client, false)
			}},
			provisionStep{"token lifetime", func() ([][2]string, error) {
				return nil, reconcileTokenLifetime(context.Background(), client)
			}},
		)
	}
	if err := runProvisionSteps(steps, record); err != nil {
		fmt.Printf("❌ %v\n", err)
		os.Exit(1)
	}

	// Write credentials, K8s: patch the Secret directly; Docker Compose: write .env.
	if k8s.IsRunning() {
		if err := ensureKubernetesClient(); err != nil {
			fmt.Printf("❌ %v\n", err)
			os.Exit(1)
		}
		apps.login = output.LoginToken{Token: loginServiceToken, ID: loginTokenID, PreviousID: previousLoginID}
		apps.webhook = webhookKeys
		// A refused write does not stop the sidecar: it shares the pod with Zitadel, and the loop
		// below still holds the values and tries again.
		writeErr := apps.flush()
		if writeErr != nil {
			fmt.Printf("❌ ERROR: Storing the Zitadel credentials: %v. The sidecar tries again.\n", writeErr)
		} else if bff.ClientID != "" {
			if err := client.DeactivatePublicFrontendApp(context.Background(), projectID); err != nil {
				fmt.Printf("⚠️  Reconciling the public frontend app: %v\n", err)
			}
		}
		if patFromFile {
			if err := newTokenRotator(kc, internalAddr, domain).storeFirstBootPAT(client, accessToken, stalePAT); err != nil {
				fmt.Printf("❌ %v\n", err)
				os.Exit(1)
			}
		}

		// Allow the OIDC projection to catch up on a fresh instance before rolling the API. With
		// nothing stored yet there is nothing to hand off, and the loop does it after its write.
		if writeErr == nil {
			handoffErr := newTokenRotator(kc, internalAddr, domain).finishCredentialHandoff(client, time.Now().Add(30*time.Minute))
			if err := restartResult(webhookKeys.Recovered, handoffErr); err != nil {
				fmt.Printf("❌ %v\n", err)
				os.Exit(1)
			}
			if handoffErr != nil {
				fmt.Printf("⚠️  Credential handoff: %v\n", handoffErr)
			}
		}
	} else {
		if err := output.WriteComposeEnv(envPath, projectRoot, apiClientID, apiClientSecret, loginServiceToken, loginUserID, webhookKeys.IDPSync, webhookKeys.ComplementToken, bff); err != nil {
			fmt.Printf("❌ Failed to write config files: %v\n", err)
			os.Exit(1)
		}
	}

	fmt.Println()
	fmt.Println("==========================================")
	fmt.Println("✅ Zitadel initialization complete!")
	fmt.Println("==========================================")
	fmt.Println()
	fmt.Printf("BFF Client ID: %s\n", bff.ClientID)
	fmt.Printf("API Client ID: %s\n", apiClientID)
	fmt.Println()

	// In Kubernetes the sidecar must not exit (Deployment restartPolicy: Always
	// would cause a restart loop). Serve a health endpoint while renewing Zitadel tokens.
	if k8s.IsRunning() {
		healthPort := os.Getenv("HEALTH_PORT")
		if healthPort == "" {
			healthPort = "8081"
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, "ok")
		})
		go func() {
			fmt.Printf("Health endpoint listening on :%s/healthz\n", healthPort)
			if err := http.ListenAndServe(":"+healthPort, mux); err != nil {
				fmt.Printf("⚠️  Health server error: %v\n", err)
			}
		}()
		fmt.Println("Provisioning complete. The sidecar will reconcile apps and check token expiry periodically.")
		rotator := newTokenRotator(kc, internalAddr, domain)
		rotator.rotateForever(context.Background(), client, accessToken, apps.reconcile)
	}

	fmt.Println(output.ComposeClosingMessage())
}

// sync smoke test 1779753492
