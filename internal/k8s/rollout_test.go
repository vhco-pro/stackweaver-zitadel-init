// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func deploymentJSON(resourceVersion, revision string) string {
	return `{"metadata":{"resourceVersion":"` + resourceVersion + `"},"spec":{"template":{"metadata":{"annotations":{"` +
		RevisionAnnotation + `":"` + revision + `"}}}}}`
}

func TestAtRevision(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		status  int
		ready   bool
		patched bool
	}{
		{"at the revision", deploymentJSON("100", "r2"), 200, true, false},
		{"older revision: roll it", deploymentJSON("100", "r1"), 200, true, true},
		{"no revision yet: roll it", deploymentJSON("100", ""), 200, true, true},
		{"older revision, not ready: wait", deploymentJSON("100", "r1"), 200, false, false},
		{"absent", `{}`, 404, true, false},
	}
	for _, c := range cases {
		var patch map[string]any
		client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				_ = json.NewDecoder(r.Body).Decode(&patch)
				_, _ = io.WriteString(w, `{}`)
				return
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		err := client.AtRevision("sw-api", "sw", "r2", func() bool { return c.ready })
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if (patch != nil) != c.patched {
			t.Errorf("%s: patched = %t; want %t", c.name, patch != nil, c.patched)
		}
		if patch != nil {
			ann := patch["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"].(map[string]any)
			if ann[RevisionAnnotation] != "r2" {
				t.Errorf("%s: patch %v does not carry the revision", c.name, patch)
			}
		}
	}
}

func TestConsumersAtRevisionStopsWhenTheRevisionMovedOn(t *testing.T) {
	t.Setenv("K8S_API_DEPLOYMENT", "sw-api")
	t.Setenv("K8S_FRONTEND_DEPLOYMENT", "")
	patched := false
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patched = true
		}
		_, _ = io.WriteString(w, deploymentJSON("100", "r1"))
	}))
	err := ConsumersAtRevision(client, "sw", "r2", nil, func() bool { return false })
	if err != nil || patched {
		t.Fatalf("patched = %t, err = %v; a revision a later run replaced must not be rolled to", patched, err)
	}
}

func TestAtRevisionRejectsStalePatch(t *testing.T) {
	resourceVersion, revision := "100", "r1"
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, deploymentJSON(resourceVersion, revision))
			return
		}
		var patch struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			t.Errorf("decoding the Deployment patch: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if version := patch.Metadata.ResourceVersion; version != "" && version != resourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		revision = patch.Spec.Template.Metadata.Annotations[RevisionAnnotation]
		resourceVersion = "101"
		_, _ = io.WriteString(w, `{}`)
	}))

	err := client.AtRevision("sw-api", "sw", "r2", func() bool {
		// The newer handoff patches the Deployment while the older handoff is paused.
		if err := client.AtRevision("sw-api", "sw", "r3", nil); err != nil {
			t.Fatalf("applying the newer revision: %v", err)
		}
		return true
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 409") {
		t.Fatalf("applying the older revision returned %v, want HTTP 409", err)
	}
	if err := client.AtRevision("sw-api", "sw", "r3", func() bool {
		t.Error("the next handoff should find the newer revision already applied")
		return false
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAtRevisionLeavesWatchedDeploymentToReloader(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("request = %s, want only GET", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"metadata":{"annotations":{"secret.reloader.stakater.com/reload":"settings, zitadel"}}}`)
	}))
	if err := client.AtRevision("sw-api", "sw", "new", nil); err != nil {
		t.Fatal(err)
	}
}
