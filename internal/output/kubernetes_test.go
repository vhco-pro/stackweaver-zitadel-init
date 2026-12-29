// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package output

import "testing"

func TestDiffers(t *testing.T) {
	existing := map[string]string{"client-id": "a", "client-secret": "s", "other": "x"}
	cases := []struct {
		name string
		data map[string]string
		want bool
	}{
		{"same values", map[string]string{"client-id": "a", "client-secret": "s"}, false},
		{"a new value", map[string]string{"client-id": "b"}, true},
		{"a new key", map[string]string{"bff-client-id": "c"}, true},
		{"nothing to write", map[string]string{}, false},
	}
	for _, c := range cases {
		if got := differs(c.data, existing); got != c.want {
			t.Errorf("%s: differs = %t, want %t", c.name, got, c.want)
		}
	}
}

func TestCredentialPatchWritesOnlyNewValues(t *testing.T) {
	got := credentialPatch(map[string]string{"client-id": "a", "login-service-user-token": "", "login-service-user-token-id": "", "client-secret": ""})
	if len(got) != 1 || got["client-id"] != "a" {
		t.Errorf("patch = %v: an empty value would put back or blank what is stored", got)
	}
}
