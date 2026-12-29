// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// SecretNamespace is the configured namespace or the one the pod runs in.
func SecretNamespace() string {
	if ns := os.Getenv("K8S_NAMESPACE"); ns != "" {
		return ns
	}
	if data, err := os.ReadFile(NamespacePath); err == nil {
		return strings.TrimSpace(string(data))
	}
	return ""
}

// Secret is the subset of a core/v1 Secret this client needs: the name and the
// base64-decoded data map.
type Secret struct {
	Name            string
	ResourceVersion string
	Data            map[string][]byte
}

// GetSecret reads a Secret and reports its existence tri-state:
//
//	(secret, true,  nil)   the Secret exists
//	(nil,    false, nil)   the Secret does not exist (HTTP 404)
//	(nil,    false, err)   the answer is unknown (RBAC, network, malformed body)
//
// The third case is the whole point of the tri-state: a create path must never
// read "I could not tell" as "absent, go ahead and write".
func (k *Client) GetSecret(secretName, namespace string) (*Secret, bool, error) {
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", k.apiBase, namespace, secretName)
	res, err := k.do(http.MethodGet, url, "", nil)
	if err != nil {
		return nil, false, fmt.Errorf("getting Secret %q: %w", secretName, err)
	}
	if res.status == http.StatusNotFound {
		return nil, false, nil
	}
	if res.status < 200 || res.status >= 300 {
		return nil, false, fmt.Errorf("getting Secret %q returned HTTP %d: %s",
			secretName, res.status, strings.TrimSpace(string(res.body)))
	}

	var payload struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(res.body, &payload); err != nil {
		return nil, false, fmt.Errorf("decoding Secret %q: %w", secretName, err)
	}

	secret := &Secret{
		Name:            secretName,
		ResourceVersion: payload.Metadata.ResourceVersion,
		Data:            make(map[string][]byte, len(payload.Data)),
	}
	for key, encoded := range payload.Data {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, false, fmt.Errorf("decoding key %q of Secret %q: %w", key, secretName, err)
		}
		secret.Data[key] = decoded
	}
	return secret, true, nil
}

// ReadAllSecretKeys reads all keys from a Secret and returns them as a decoded,
// whitespace-trimmed string map. A missing Secret yields an empty map and no
// error; any other failure is reported so callers do not mistake "unreadable"
// for "empty".
func (k *Client) ReadAllSecretKeys(secretName, namespace string) (map[string]string, error) {
	secret, found, err := k.GetSecret(secretName, namespace)
	if err != nil {
		return nil, err
	}
	if !found {
		return map[string]string{}, nil
	}
	return secret.values(), nil
}

func (secret *Secret) values() map[string]string {
	result := make(map[string]string, len(secret.Data))
	for key, value := range secret.Data {
		result[key] = strings.TrimSpace(string(value))
	}
	return result
}

// ReadSecretKey reads a single key from a Secret.
// Returns an empty string when the Secret or the key is absent.
func (k *Client) ReadSecretKey(secretName, namespace, key string) (string, error) {
	all, err := k.ReadAllSecretKeys(secretName, namespace)
	if err != nil {
		return "", err
	}
	return all[key], nil
}

// ReadSecretVersioned reads a Secret's decoded, whitespace-trimmed values and its
// resourceVersion, for a later PatchSecretIfUnchanged.
func (k *Client) ReadSecretVersioned(secretName, namespace string) (map[string]string, string, error) {
	secret, found, err := k.GetSecret(secretName, namespace)
	if err != nil {
		return nil, "", err
	}
	if !found {
		return nil, "", fmt.Errorf("reading Secret %q: the Secret must exist", secretName)
	}
	if secret.ResourceVersion == "" {
		return nil, "", fmt.Errorf("reading Secret %q: Kubernetes returned no resource version", secretName)
	}
	return secret.values(), secret.ResourceVersion, nil
}

// ErrSecretPatchRejected indicates Kubernetes refused the patch.
var ErrSecretPatchRejected = errors.New("Secret patch rejected")

// PatchSecretIfUnchanged patches the Secret with stringData only while it is still at
// resourceVersion: the API server answers 409 otherwise, which is reported as a conflict.
func (k *Client) PatchSecretIfUnchanged(secretName, namespace, resourceVersion string, data map[string]string) (bool, error) {
	if resourceVersion == "" {
		return false, fmt.Errorf("patching Secret %q: a resource version is required", secretName)
	}
	body, err := json.Marshal(map[string]any{
		"metadata":   map[string]string{"resourceVersion": resourceVersion},
		"stringData": data,
	})
	if err != nil {
		return false, fmt.Errorf("encoding Secret patch: %w", err)
	}
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/secrets/%s", k.apiBase, namespace, secretName)
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("building Secret patch request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+k.bearer())
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := k.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("patching Secret %q: %w", secretName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return true, nil
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
		return false, fmt.Errorf("patching Secret %q: %w (HTTP %d)", secretName, ErrSecretPatchRejected, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("patching Secret %q returned HTTP %d", secretName, resp.StatusCode)
	}
	return false, nil
}

// UpdateSecret writes the patch build returns for the Secret's current values, only while the
// Secret is still at the version build saw, and starts over on a conflict (up to five times).
// An empty patch writes nothing. It reports whether it wrote.
func (k *Client) UpdateSecret(secretName, namespace string, build func(stored map[string]string) map[string]string) (bool, error) {
	for range 5 {
		stored, version, err := k.ReadSecretVersioned(secretName, namespace)
		if err != nil {
			return false, err
		}
		patch := build(stored)
		if len(patch) == 0 {
			return false, nil
		}
		conflict, err := k.PatchSecretIfUnchanged(secretName, namespace, version, patch)
		if err != nil {
			return false, err
		}
		if !conflict {
			return true, nil
		}
	}
	return false, fmt.Errorf("secret %q kept changing while it was updated", secretName)
}
