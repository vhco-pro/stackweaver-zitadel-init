// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// WarnPod records a Warning Event on a pod, which `kubectl describe pod` and `kubectl get events`
// show, so a failure an operator must act on is visible outside the logs.
func (k *Client) WarnPod(namespace, podName, podUID, reason, message string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(map[string]any{
		"metadata":       map[string]string{"generateName": podName + "."},
		"involvedObject": map[string]string{"kind": "Pod", "namespace": namespace, "name": podName, "uid": podUID, "apiVersion": "v1"},
		"type":           "Warning",
		"reason":         reason,
		"message":        message,
		"source":         map[string]string{"component": "zitadel-init"},
		"firstTimestamp": now,
		"lastTimestamp":  now,
		"count":          1,
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/api/v1/namespaces/%s/events", k.apiBase, namespace)
	res, err := k.do(http.MethodPost, url, "application/json", body)
	if err != nil {
		return fmt.Errorf("recording event %s: %w", reason, err)
	}
	if res.status < 200 || res.status >= 300 {
		return fmt.Errorf("recording event %s returned HTTP %d: %s", reason, res.status, strings.TrimSpace(string(res.body)))
	}
	return nil
}
