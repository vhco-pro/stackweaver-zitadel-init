// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWriteDenyListOpensTheAPIService(t *testing.T) {
	env := map[string]string{
		"ZITADEL_DENY_LIST_ALLOW": "sw-api,10.1.2.3/32",
		"ZITADEL_DENY_LIST_PATH":  "/zitadel-db/deny-list.yaml",
	}
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.96.0.20")}, nil
	}
	var gotPath string
	var gotData []byte
	write := func(p string, b []byte, _ os.FileMode) error { gotPath, gotData = p, b; return nil }

	if err := writeDenyList(context.Background(), func(k string) string { return env[k] }, lookup, write); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/zitadel-db/deny-list.yaml" {
		t.Errorf("wrote %s", gotPath)
	}
	out := string(gotData)
	for _, want := range []string{"HTTPClient:\n  DenyList:\n", `"10.96.0.21/32"`, `"10.96.0.16/30"`, `"169.254.0.0/16"`} {
		if !strings.Contains(out, want) {
			t.Errorf("deny list lacks %s:\n%s", want, out)
		}
	}
	for _, open := range []string{`"10.96.0.20/32"`, `"10.0.0.0/8"`, `"10.1.2.3/32"`} {
		if strings.Contains(out, open) {
			t.Errorf("deny list holds %s:\n%s", open, out)
		}
	}
}

func TestWriteDenyListNeedsAPath(t *testing.T) {
	err := writeDenyList(context.Background(), func(string) string { return "" }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "ZITADEL_DENY_LIST_PATH") {
		t.Fatalf("error = %v", err)
	}
}

func TestDenyListOnly(t *testing.T) {
	if !denyListOnly(func(string) string { return " deny-list " }) || denyListOnly(func(string) string { return "reconcile" }) {
		t.Fatal("denyListOnly does not match ZITADEL_INIT_MODE=deny-list alone")
	}
}

func TestWriteDenyListContinuesWhenAnOptionalHostDoesNotResolve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := map[string]string{
			"ZITADEL_DENY_LIST_ALLOW": "sw-api,missing.example.test,10.1.2.3",
			"ZITADEL_DENY_LIST_PATH":  "/deny-list.yaml",
		}
		lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "sw-api" {
				return []netip.Addr{netip.MustParseAddr("10.96.0.20")}, nil
			}
			return nil, errors.New("no such host")
		}
		var out string
		err := writeDenyList(t.Context(), func(k string) string { return env[k] }, lookup,
			func(_ string, data []byte, _ os.FileMode) error { out = string(data); return nil })
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"10.96.0.21/32", "10.1.2.2/32", "192.168.0.0/16"} {
			if !strings.Contains(out, want) {
				t.Errorf("deny list lacks %s", want)
			}
		}
	})
}

func TestWriteDenyListRequiresTheAPIService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := map[string]string{"ZITADEL_DENY_LIST_ALLOW": "sw-api,10.1.2.3", "ZITADEL_DENY_LIST_PATH": "/deny-list.yaml"}
		lookup := func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }
		err := writeDenyList(t.Context(), func(k string) string { return env[k] }, lookup,
			func(string, []byte, os.FileMode) error {
				t.Fatal("wrote configuration without the API Service")
				return nil
			})
		if err == nil || !strings.Contains(err.Error(), "sw-api") {
			t.Fatalf("error = %v, want the API Service lookup error", err)
		}
	})
}

func TestWriteDenyListRetriesOptionalHostsTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := map[string]string{
			"ZITADEL_DENY_LIST_ALLOW": "sw-api,missing.example.test,ready.example.test",
			"ZITADEL_DENY_LIST_PATH":  "/deny-list.yaml",
		}
		attempts := 0
		lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "sw-api":
				return []netip.Addr{netip.MustParseAddr("10.96.0.20")}, nil
			case "ready.example.test":
				attempts++
				if attempts > 1 {
					return []netip.Addr{netip.MustParseAddr("192.168.10.10")}, nil
				}
			}
			return nil, errors.New("no such host")
		}
		start := time.Now()
		err := writeDenyList(t.Context(), func(k string) string { return env[k] }, lookup,
			func(_ string, data []byte, _ os.FileMode) error {
				if !strings.Contains(string(data), "192.168.10.11/32") {
					t.Error("configuration did not open the recovered destination")
				}
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || time.Since(start) != 30*time.Second {
			t.Fatalf("optional DNS attempts = %d, elapsed = %s", attempts, time.Since(start))
		}
	})
}
