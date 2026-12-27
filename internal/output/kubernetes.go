// Copyright (c) 2025 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package output

import (
	"fmt"
	"os"
	"strings"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/k8s"
)

// preserveExisting returns newValue if non-empty, otherwise falls back to the
// existing value from the K8s Secret. This prevents overwriting valid credentials
// with empty strings: Zitadel returns a client secret only when it makes one, and a
// webhook signing key is asked for only when none is stored.
func preserveExisting(newValue string, existing map[string]string, key string) string {
	if newValue != "" {
		return newValue
	}
	if v, ok := existing[key]; ok && v != "" {
		fmt.Printf("  ℹ️  Preserving existing %q from K8s Secret (not returned by Zitadel on re-run)\n", key)
		return v
	}
	return newValue
}

// WriteKubernetesSecret reads K8S_* env vars and patches the Zitadel
// Secret with the generated credentials. When Zitadel returns an empty value
// for a key (e.g. client-secret on an existing app), the existing value in the
// K8s Secret is preserved, mirroring the Docker Compose path which reads the
// existing .env before writing (see WriteComposeEnv).
func WriteKubernetesSecret(kc *k8s.Client, apiClientID, apiClientSecret, loginServiceToken, idpSyncKey, complementTokenKey string, bff BFFClient) error {
	secretName := os.Getenv("K8S_SECRET_NAME")
	namespace := os.Getenv("K8S_NAMESPACE")
	if namespace == "" {
		// Fallback: read from the service account namespace file.
		if b, err := os.ReadFile(k8s.NamespacePath); err == nil {
			namespace = strings.TrimSpace(string(b))
		}
	}
	if secretName == "" || namespace == "" {
		return fmt.Errorf("K8S_SECRET_NAME and K8S_NAMESPACE must be set")
	}

	keyClientID := config.EnvOrDefault("K8S_KEY_CLIENT_ID", "client-id")
	keyClientSecret := config.EnvOrDefault("K8S_KEY_CLIENT_SECRET", "client-secret")
	keyLoginToken := config.EnvOrDefault("K8S_KEY_LOGIN_SERVICE_USER_TOKEN", "login-service-user-token")
	keyIdpSyncKey, keyComplementTokenKey := webhookSecretKeys()
	keyBFFClientID := config.EnvOrDefault("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
	keyBFFClientSecret := bffSecretKey()

	// Read existing secret values so we can preserve those this run has no value for.
	existing, err := kc.ReadAllSecretKeys(secretName, namespace)
	if err != nil {
		return fmt.Errorf("read existing zitadel secret %q: %w", secretName, err)
	}

	data := map[string]string{
		keyClientID:           apiClientID,
		keyClientSecret:       preserveExisting(apiClientSecret, existing, keyClientSecret),
		keyLoginToken:         preserveExisting(loginServiceToken, existing, keyLoginToken),
		keyIdpSyncKey:         preserveExisting(idpSyncKey, existing, keyIdpSyncKey),
		keyComplementTokenKey: preserveExisting(complementTokenKey, existing, keyComplementTokenKey),
		keyBFFClientID:        bff.ClientID,
		keyBFFClientSecret:    preserveExisting(bff.ClientSecret, existing, keyBFFClientSecret),
	}

	if err := kc.PatchSecret(secretName, namespace, data); err != nil {
		return fmt.Errorf("patch zitadel secret %q: %w", secretName, err)
	}
	fmt.Printf("✅ Patched Kubernetes secret %q with Zitadel credentials\n", secretName)
	return nil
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
	namespace := os.Getenv("K8S_NAMESPACE")
	if namespace == "" {
		if b, err := os.ReadFile(k8s.NamespacePath); err == nil {
			namespace = strings.TrimSpace(string(b))
		}
	}
	if secretName == "" || namespace == "" {
		return nil, fmt.Errorf("K8S_SECRET_NAME and K8S_NAMESPACE must be set")
	}
	existing, err := kc.ReadAllSecretKeys(secretName, namespace)
	if err != nil {
		return nil, fmt.Errorf("reading the zitadel secret %q: %w", secretName, err)
	}
	return existing, nil
}
