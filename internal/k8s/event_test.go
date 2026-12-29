// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func TestWarnPodPostsAWarningEvent(t *testing.T) {
	var got map[string]any
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/sw/events" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	}))
	if err := client.WarnPod("sw", "sw-zitadel-abc", "pod-uid", "TokenRotationFailed", "rotating the admin PAT: API unavailable"); err != nil {
		t.Fatal(err)
	}
	obj, _ := got["involvedObject"].(map[string]any)
	if got["type"] != "Warning" || got["reason"] != "TokenRotationFailed" || obj["kind"] != "Pod" || obj["name"] != "sw-zitadel-abc" ||
		obj["uid"] != "pod-uid" || got["message"] != "rotating the admin PAT: API unavailable" {
		t.Errorf("event = %v", got)
	}
}
