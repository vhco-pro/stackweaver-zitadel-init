// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package k8s

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// deployments answers for the two consumers. A PATCH of the deployment named refuse fails.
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

// A failed restart of the API is returned, because the API may need it for a new key. The frontend
// is restarted all the same, and its own failure is a warning only.
func TestRestartConsumers_ReturnsTheFailureOfTheAPI(t *testing.T) {
	t.Setenv("K8S_SECRET_NAME", "zitadel")
	t.Setenv("K8S_NAMESPACE", "sw")
	t.Setenv("K8S_API_DEPLOYMENT", "sw-api")
	t.Setenv("K8S_FRONTEND_DEPLOYMENT", "sw-frontend")
	for _, tt := range []struct{ name, refuse, patched string }{
		{"both restart", "", "sw-api sw-frontend"},
		{"the API fails", "sw-api", "sw-frontend"},
		{"the frontend fails", "sw-frontend", "sw-api"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patched []string
			err := RestartConsumers(newTestClient(t, deployments(tt.refuse, &patched)))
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
