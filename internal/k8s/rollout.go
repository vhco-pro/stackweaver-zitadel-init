// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// RevisionAnnotation identifies the credentials revision requested by the pod template.
const RevisionAnnotation = "stackweaver.io/zitadel-credentials-revision"

// AtRevision rolls a Deployment once ready agrees and its pod template needs the revision.
// Reloader handles watched Deployments. An absent Deployment needs no rollout.
func (k *Client) AtRevision(deploymentName, namespace, rev string, ready func() bool) error {
	url := fmt.Sprintf("%s/apis/apps/v1/namespaces/%s/deployments/%s", k.apiBase, namespace, deploymentName)
	res, err := k.do(http.MethodGet, url, "", nil)
	if err != nil {
		return fmt.Errorf("getting deployment %q: %w", deploymentName, err)
	}
	if res.status == http.StatusNotFound {
		return nil
	}
	if res.status < 200 || res.status >= 300 {
		return fmt.Errorf("getting deployment %q returned HTTP %d: %s", deploymentName, res.status, strings.TrimSpace(string(res.body)))
	}
	var d struct {
		Metadata struct {
			ResourceVersion string            `json:"resourceVersion"`
			Annotations     map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Template struct {
				Metadata struct {
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(res.body, &d); err != nil {
		return fmt.Errorf("decoding deployment %q: %w", deploymentName, err)
	}
	if d.Metadata.Annotations["reloader.stakater.com/auto"] == "true" {
		return nil
	}
	secretName := os.Getenv("K8S_SECRET_NAME")
	for name := range strings.SplitSeq(d.Metadata.Annotations["secret.reloader.stakater.com/reload"], ",") {
		if secretName != "" && strings.TrimSpace(name) == secretName {
			return nil
		}
	}
	if d.Spec.Template.Metadata.Annotations[RevisionAnnotation] != rev {
		if ready != nil && !ready() {
			fmt.Printf("  ℹ️  %q takes the new credentials once Zitadel resolves the app\n", deploymentName)
			return nil
		}
		fmt.Printf("  → rolling %q to credentials revision %s ...\n", deploymentName, rev)
		// A newer handoff can update the Deployment after ready checks the Secret.
		return k.patchRevision(url, deploymentName, rev, d.Metadata.ResourceVersion)
	}
	return nil
}

func (k *Client) patchRevision(url, deploymentName, rev, resourceVersion string) error {
	body, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": resourceVersion},
		"spec": map[string]any{"template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]string{RevisionAnnotation: rev}},
		}},
	})
	if err != nil {
		return fmt.Errorf("encoding deployment patch for %q: %w", deploymentName, err)
	}
	res, err := k.do(http.MethodPatch, url, "application/strategic-merge-patch+json", body)
	if err != nil {
		return fmt.Errorf("patching deployment %q: %w", deploymentName, err)
	}
	if res.status < 200 || res.status >= 300 {
		return fmt.Errorf("patching deployment %q returned HTTP %d: %s", deploymentName, res.status, strings.TrimSpace(string(res.body)))
	}
	return nil
}

// ConsumersAtRevision rolls the API Deployment once ready agrees and rev is still current.
func ConsumersAtRevision(k *Client, namespace, rev string, ready, current func() bool) error {
	name := os.Getenv("K8S_API_DEPLOYMENT")
	if name == "" {
		return nil
	}
	return k.AtRevision(name, namespace, rev, func() bool {
		return (ready == nil || ready()) && (current == nil || current())
	})
}
