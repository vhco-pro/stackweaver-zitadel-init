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

type SecretUpdater interface {
	UpdateSecret(secretName, namespace string, build func(map[string]string) map[string]string) (bool, error)
}

// WriteKubernetesSecret stores the credentials returned by this provisioning run.
// App credentials are published only while their original pair in observedApps still matches.
// Each change gets a revision that the API uses to reload its credentials.
func WriteKubernetesSecret(kc SecretUpdater, apiClientID, apiClientSecret string, login LoginToken, idpSyncKey, complementTokenKey string, bff BFFClient, observedApps map[string]string) error {
	secretName, namespace := os.Getenv("K8S_SECRET_NAME"), k8s.SecretNamespace()
	if secretName == "" || namespace == "" {
		return fmt.Errorf("K8S_SECRET_NAME and K8S_NAMESPACE must be set")
	}

	keyClientID, keyClientSecret := APIIDKey(), APISecretKey()
	keyIdpSyncKey, keyComplementTokenKey := webhookSecretKeys()
	keyBFFClientID := BFFIDKey()
	keyBFFClientSecret := BFFSecretKey()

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
		haveBFFSecret := stored[keyBFFClientSecret] != ""
		// Check both keys on every patch attempt, including after a version conflict.
		// A pair already published needs no write, and a newer pair supersedes this one.
		if stored[keyClientID] != observedApps[keyClientID] || stored[keyClientSecret] != observedApps[keyClientSecret] {
			delete(patch, keyClientID)
			delete(patch, keyClientSecret)
		}
		if stored[keyBFFClientID] != observedApps[keyBFFClientID] || stored[keyBFFClientSecret] != observedApps[keyBFFClientSecret] {
			delete(patch, keyBFFClientID)
			delete(patch, keyBFFClientSecret)
		}
		// A new login user supplies both the token and its ID. A rotation may already have
		// published them while provisioning was in progress.
		if login.Token != "" && stored[LoginTokenIDKey()] == login.PreviousID {
			patch[LoginTokenKey()] = login.Token
			patch[LoginTokenIDKey()] = login.ID
		}
		if differs(patch, stored) {
			patch[RevisionKey()] = time.Now().UTC().Format("20060102T150405.000000000Z")
		} else {
			patch = map[string]string{}
		}
		// The marker is no credential, so removing it alone gives the API no new revision.
		if stored[BFFIssueKey] != "" && (haveBFFSecret || patch[keyBFFClientSecret] != "") {
			patch[BFFIssueKey] = ""
		}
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

// MarkBFFIssuePending stores the marker that Zitadel is about to issue a BFF client secret. It fails
// when the stored BFF credentials are no longer the ones in observedApps.
func MarkBFFIssuePending(kc SecretUpdater, observedApps map[string]string) error {
	secretName, namespace := os.Getenv("K8S_SECRET_NAME"), k8s.SecretNamespace()
	changed := false
	_, err := kc.UpdateSecret(secretName, namespace, func(stored map[string]string) map[string]string {
		changed = stored[BFFIDKey()] != observedApps[BFFIDKey()] || stored[BFFSecretKey()] != observedApps[BFFSecretKey()]
		if changed || stored[BFFIssueKey] == BFFIssuePending {
			return nil
		}
		return map[string]string{BFFIssueKey: BFFIssuePending}
	})
	if err != nil {
		return fmt.Errorf("marking the Zitadel Secret %q before the client secret is issued: %w", secretName, err)
	}
	if changed {
		return fmt.Errorf("marking the Zitadel Secret %q: its BFF credentials changed meanwhile", secretName)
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

const (
	// BFFIssueKey holds BFFIssuePending from right before Zitadel issues a BFF client secret until
	// that secret is stored. A run that finds it without a stored secret knows that nobody received
	// the secret, so it may issue another one.
	BFFIssueKey     = "bff-client-secret-issue"
	BFFIssuePending = "pending"
)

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

func APIIDKey() string {
	return config.EnvOrDefault("K8S_KEY_CLIENT_ID", "client-id")
}

func APISecretKey() string {
	return config.EnvOrDefault("K8S_KEY_CLIENT_SECRET", "client-secret")
}

func BFFIDKey() string {
	return config.EnvOrDefault("K8S_KEY_BFF_CLIENT_ID", "bff-client-id")
}

// BFFSecretKey is the Zitadel Secret key holding the BFF client secret.
func BFFSecretKey() string {
	return config.EnvOrDefault("K8S_KEY_BFF_CLIENT_SECRET", "bff-client-secret")
}

// webhookSecretKeys are the Zitadel Secret keys holding the signing keys of the Actions webhooks.
func webhookSecretKeys() (idpSync, complementToken string) {
	return config.EnvOrDefault("K8S_KEY_WEBHOOK_IDP_SYNC_KEY", "webhook-idp-sync-key"),
		config.EnvOrDefault("K8S_KEY_WEBHOOK_COMPLEMENT_TOKEN_KEY", "webhook-complement-token-key")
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
