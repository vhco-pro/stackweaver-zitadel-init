// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package output

import (
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/k8s"
)

// WriteKubernetesSecret stores the credentials returned by this provisioning run.
// Each change gets a revision that the API uses to reload its credentials.
func WriteKubernetesSecret(kc *k8s.Client, apiClientID, apiClientSecret string, login LoginToken, idpSyncKey, complementTokenKey string, bff BFFClient) error {
	secretName, namespace := os.Getenv("K8S_SECRET_NAME"), k8s.SecretNamespace()
	if secretName == "" || namespace == "" {
		return fmt.Errorf("K8S_SECRET_NAME and K8S_NAMESPACE must be set")
	}

	keyClientID := config.EnvOrDefault("K8S_KEY_CLIENT_ID", "client-id")
	keyClientSecret := config.EnvOrDefault("K8S_KEY_CLIENT_SECRET", "client-secret")
	keyIdpSyncKey, keyComplementTokenKey := webhookSecretKeys()
	keyBFFClientID := config.EnvOrDefault("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
	keyBFFClientSecret := bffSecretKey()

	produced := credentialPatch(map[string]string{
		keyClientID:           apiClientID,
		keyClientSecret:       apiClientSecret,
		keyIdpSyncKey:         idpSyncKey,
		keyComplementTokenKey: complementTokenKey,
		keyBFFClientID:        bff.ClientID,
		keyBFFClientSecret:    bff.ClientSecret,
	})
	wrote, err := kc.UpdateSecret(secretName, namespace, func(stored map[string]string) map[string]string {
		patch := maps.Clone(produced)
		// A new login user supplies both the token and its ID. A rotation may already have
		// published them while provisioning was in progress.
		if login.Token != "" && stored[LoginTokenIDKey()] == login.PreviousID {
			patch[LoginTokenKey()] = login.Token
			patch[LoginTokenIDKey()] = login.ID
		}
		if !differs(patch, stored) {
			return nil
		}
		patch[RevisionKey()] = time.Now().UTC().Format("20060102T150405.000000000Z")
		return patch
	})
	if err != nil {
		return fmt.Errorf("patching Zitadel Secret %q: %w", secretName, err)
	}
	if wrote {
		fmt.Printf("✅ Patched Kubernetes secret %q with Zitadel credentials\n", secretName)
	}
	return nil
}

// credentialPatch includes only values returned by Zitadel.
func credentialPatch(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for key, value := range values {
		if value != "" {
			out[key] = value
		}
	}
	return out
}

func differs(data, existing map[string]string) bool {
	for key, value := range data {
		if old, ok := existing[key]; !ok || old != value {
			return true
		}
	}
	return false
}

type LoginToken struct{ Token, ID, PreviousID string }

func LoginTokenKey() string {
	return config.EnvOrDefault("K8S_KEY_LOGIN_SERVICE_USER_TOKEN", "login-service-user-token")
}

func LoginTokenIDKey() string {
	return config.EnvOrDefault("K8S_KEY_LOGIN_SERVICE_USER_TOKEN_ID", "login-service-user-token-id")
}

func AdminPATIDKey() string {
	return config.EnvOrDefault("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
}

func RevisionKey() string {
	return config.EnvOrDefault("K8S_KEY_CREDENTIALS_REVISION", "credentials-revision")
}

// bffSecretKey is the Zitadel Secret key holding the BFF client secret.
func bffSecretKey() string {
	return config.EnvOrDefault("K8S_KEY_BFF_CLIENT_SECRET", "bff-client-secret")
}

// webhookSecretKeys are the Zitadel Secret keys holding the signing keys of the Actions webhooks.
func webhookSecretKeys() (idpSync, complementToken string) {
	return config.EnvOrDefault("K8S_KEY_WEBHOOK_IDP_SYNC_KEY", "webhook-idp-sync-key"),
		config.EnvOrDefault("K8S_KEY_WEBHOOK_COMPLEMENT_TOKEN_KEY", "webhook-complement-token-key")
}

// HasStoredKubernetesBFFSecret reports whether the Zitadel Secret already holds a BFF client
// secret, so an existing BFF app is not given a new secret on every pod start.
func HasStoredKubernetesBFFSecret(kc *k8s.Client) (bool, error) {
	stored, err := storedZitadelSecret(kc)
	return stored[bffSecretKey()] != "", err
}

// MissingKubernetesWebhookKeys reports which webhook signing keys the Zitadel Secret does not hold.
// A Secret that cannot be read is an error, never a missing key: a key may be renewed on this answer.
func MissingKubernetesWebhookKeys(kc *k8s.Client) (idpSync, complementToken bool, err error) {
	stored, err := storedZitadelSecret(kc)
	if err != nil {
		return false, false, err
	}
	idpSyncKey, complementTokenKey := webhookSecretKeys()
	return stored[idpSyncKey] == "", stored[complementTokenKey] == "", nil
}

func storedZitadelSecret(kc *k8s.Client) (map[string]string, error) {
	secretName := os.Getenv("K8S_SECRET_NAME")
	namespace := k8s.SecretNamespace()
	if secretName == "" || namespace == "" {
		return nil, fmt.Errorf("K8S_SECRET_NAME and K8S_NAMESPACE must be set")
	}
	existing, err := kc.ReadAllSecretKeys(secretName, namespace)
	if err != nil {
		return nil, fmt.Errorf("reading the zitadel secret %q: %w", secretName, err)
	}
	return existing, nil
}
