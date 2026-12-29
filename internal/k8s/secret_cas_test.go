// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package k8s

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"testing"
)

func TestReadSecretVersioned(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"42"},"data":{"admin-pat":"`+
			base64.StdEncoding.EncodeToString([]byte(" tok \n"))+`"}}`)
	}))
	data, version, err := client.ReadSecretVersioned("z", "sw")
	if err != nil {
		t.Fatal(err)
	}
	if version != "42" || data["admin-pat"] != "tok" {
		t.Errorf("data = %v, version = %q", data, version)
	}
}

func TestPatchSecretIfUnchangedSendsTheVersion(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.Header.Get("Content-Type") != "application/merge-patch+json" {
			t.Errorf("%s with %s", r.Method, r.Header.Get("Content-Type"))
		}
		var body struct {
			Metadata   struct{ ResourceVersion string } `json:"metadata"`
			StringData map[string]string                `json:"stringData"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Metadata.ResourceVersion != "42" || body.StringData["admin-pat"] != "new" {
			t.Errorf("body = %+v", body)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	conflict, err := client.PatchSecretIfUnchanged("z", "sw", "42", map[string]string{"admin-pat": "new"})
	if err != nil || conflict {
		t.Fatalf("conflict = %t, err = %v", conflict, err)
	}
}

func TestPatchSecretIfUnchangedReportsAConflict(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"kind":"Status","code":409}`)
	}))
	conflict, err := client.PatchSecretIfUnchanged("z", "sw", "41", map[string]string{"a": "b"})
	if err != nil || !conflict {
		t.Fatalf("conflict = %t, err = %v; want a conflict and no error", conflict, err)
	}
}

func TestBearerRereadsTheTokenFile(t *testing.T) {
	f := t.TempDir() + "/token"
	c := &Client{token: "start", tokenFile: f}
	if got := c.bearer(); got != "start" {
		t.Errorf("without a file bearer = %q", got)
	}
	if err := os.WriteFile(f, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := c.bearer(); got != "rotated" {
		t.Errorf("bearer = %q, want the file's rotated token", got)
	}
}

func TestUpdateSecretRetriesOnConflict(t *testing.T) {
	version, patches := 1, 0
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"`+strconv.Itoa(version)+`"},"data":{}}`)
			return
		}
		patches++
		if patches == 1 {
			version++ // someone else wrote meanwhile
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	calls := 0
	wrote, err := client.UpdateSecret("z", "sw", func(map[string]string) map[string]string {
		calls++
		return map[string]string{"k": "v"}
	})
	if err != nil || !wrote || calls != 2 || patches != 2 {
		t.Fatalf("wrote = %t, err = %v, calls = %d, patches = %d; want one retry", wrote, err, calls, patches)
	}
}

func TestUpdateSecretWritesNothingForAnEmptyPatch(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
		}
		_, _ = io.WriteString(w, `{"metadata":{"resourceVersion":"1"},"data":{}}`)
	}))
	wrote, err := client.UpdateSecret("z", "sw", func(map[string]string) map[string]string { return nil })
	if err != nil || wrote {
		t.Fatalf("wrote = %t, err = %v", wrote, err)
	}
}

func TestPatchSecretClassifiesRefusals(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusRequestTimeout, http.StatusBadGateway} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			}))
			_, err := client.PatchSecretIfUnchanged("z", "sw", "42", map[string]string{"a": "b"})
			wantRefusal := code == http.StatusForbidden || code == http.StatusUnprocessableEntity
			if err == nil || errors.Is(err, ErrSecretPatchRejected) != wantRefusal {
				t.Fatalf("patch returned %v, want refusal = %t", err, wantRefusal)
			}
		})
	}
}
