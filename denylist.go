// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/denylist"
)

// denyListOnly reports whether this run is the Helm chart's deny-list init container (#1205),
// which writes the bundled Zitadel's outbound deny list and exits.
func denyListOnly(getenv func(string) string) bool {
	return strings.TrimSpace(getenv("ZITADEL_INIT_MODE")) == "deny-list"
}

const (
	apiDNSWait      = 2 * time.Minute
	optionalDNSWait = 30 * time.Second
)

// writeDenyList builds the deny list around the comma-separated ZITADEL_DENY_LIST_ALLOW entries
// and writes it as a Zitadel configuration file to ZITADEL_DENY_LIST_PATH.
func writeDenyList(ctx context.Context, getenv func(string) string, lookup denylist.Lookup, writeFile func(string, []byte, os.FileMode) error) error {
	path := strings.TrimSpace(getenv("ZITADEL_DENY_LIST_PATH"))
	if path == "" {
		return fmt.Errorf("ZITADEL_DENY_LIST_PATH is required in deny-list mode")
	}
	// The chart puts the required API Service ahead of the optional destinations.
	api, extra, _ := strings.Cut(getenv("ZITADEL_DENY_LIST_ALLOW"), ",")
	if strings.TrimSpace(api) == "" {
		return fmt.Errorf("ZITADEL_DENY_LIST_ALLOW must start with the API Service")
	}
	allowed, err := denylist.Resolve(ctx, []string{api}, lookup, apiDNSWait, nil)
	if err != nil {
		return err
	}
	optional, err := denylist.Resolve(ctx, strings.Split(extra, ","), lookup, optionalDNSWait, func(err error) {
		fmt.Printf("⚠️  %v. Restart the Zitadel pod after the name resolves.\n", err)
	})
	if err != nil {
		return err
	}
	allowed = append(allowed, optional...)
	list, err := denylist.Build(allowed)
	if err != nil {
		return err
	}
	for _, p := range allowed {
		fmt.Printf("ℹ️  Zitadel may call %s\n", p)
	}
	if err := writeFile(path, []byte(denylist.YAML(list)), 0o644); err != nil {
		return fmt.Errorf("writing the deny list to %s: %w", path, err)
	}
	fmt.Printf("✅ Wrote %d deny-list entries to %s\n", len(list), path)
	return nil
}

func lookupAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func runDenyList() {
	if err := writeDenyList(context.Background(), os.Getenv, lookupAddrs, os.WriteFile); err != nil {
		fmt.Printf("❌ %v\n", err)
		os.Exit(1)
	}
}
