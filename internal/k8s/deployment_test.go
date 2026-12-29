// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// deployments records the rollout targets. A PATCH of the deployment named refuse fails.
func deployments(refuse string, patched *[]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if r.Method == http.MethodPatch {
			if name == refuse {
				w.WriteHeader(http.StatusConflict)
				return
			}
			*patched = append(*patched, name)
		}
		_, _ = io.WriteString(w, `{"metadata":{}}`)
	})
}

func TestConsumersAtRevisionRollsOnlyTheAPI(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "sw")
	t.Setenv("K8S_API_DEPLOYMENT", "sw-api")
	t.Setenv("K8S_FRONTEND_DEPLOYMENT", "sw-frontend")
	for _, tt := range []struct{ name, refuse, patched string }{
		{"API restarts", "", "sw-api"},
		{"API rollout fails", "sw-api", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patched []string
			err := ConsumersAtRevision(newTestClient(t, deployments(tt.refuse, &patched)), "sw", "rev", nil, nil)
			if wantErr := tt.refuse == "sw-api"; (err != nil) != wantErr {
				t.Errorf("error = %v, want one: %v", err, wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "sw-api") {
				t.Errorf("error = %v, want one that names the deployment", err)
			}
			if got := strings.Join(patched, " "); got != tt.patched {
				t.Errorf("restarted %q, want %q", got, tt.patched)
			}
		})
	}
}
