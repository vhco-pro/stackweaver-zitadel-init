// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

// Package denylist builds the bundled Zitadel's HTTPClient.DenyList after DNS can resolve the API
// Service and the operator's additional destinations.
package denylist

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// openable are the ranges Zitadel may not call unless an allowed address falls inside them:
// RFC 1918, loopback, shared address space, "this network", benchmark, IPv6 loopback, unspecified
// and unique local.
var openable = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
}

// No allowed entry may overlap the closed link-local ranges.
var closed = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
}

// Build returns the deny list: every closed range, and every openable range with the allowed
// prefixes cut out of it. An allowed prefix that overlaps a closed range is an error.
func Build(allowed []netip.Prefix) ([]netip.Prefix, error) {
	for _, a := range allowed {
		for _, c := range closed {
			if a.Overlaps(c) {
				return nil, fmt.Errorf("%s overlaps the closed link-local range %s", a, c)
			}
		}
	}
	out := make([]netip.Prefix, 0, len(openable)+len(closed))
	for _, r := range openable {
		out = subtract(out, r, allowed)
	}
	return append(out, closed...), nil
}

// subtract appends to out the parts of r that no allowed prefix covers, as the fewest prefixes:
// r is kept whole when nothing overlaps it, dropped when an allowed prefix covers it, and otherwise
// split in two halves.
func subtract(out []netip.Prefix, r netip.Prefix, allowed []netip.Prefix) []netip.Prefix {
	overlaps := false
	for _, a := range allowed {
		if a.Bits() <= r.Bits() && a.Contains(r.Addr()) {
			return out
		}
		if a.Overlaps(r) {
			overlaps = true
		}
	}
	if !overlaps {
		return append(out, r)
	}
	lo, hi := halves(r)
	return subtract(subtract(out, lo, allowed), hi, allowed)
}

// halves splits r, which is not a single address, into its two halves.
func halves(r netip.Prefix) (netip.Prefix, netip.Prefix) {
	bits := r.Bits() + 1
	lo := netip.PrefixFrom(r.Addr(), bits)
	b := r.Addr().AsSlice()
	b[(bits-1)/8] |= 0x80 >> ((bits - 1) % 8)
	hiAddr, _ := netip.AddrFromSlice(b)
	return lo, netip.PrefixFrom(hiAddr, bits)
}

// Lookup resolves a host name to its addresses.
type Lookup func(ctx context.Context, host string) ([]netip.Addr, error)

// Resolve turns addresses, CIDRs and hostnames into prefixes. Hostnames resolve in parallel
// and retry within a shared timeout. If warn is set, unresolved hosts are reported and skipped.
// Blank entries are skipped.
func Resolve(ctx context.Context, entries []string, lookup Lookup, timeout time.Duration, warn func(error)) ([]netip.Prefix, error) {
	type entry struct {
		host   string
		prefix netip.Prefix
		addrs  []netip.Addr
		err    error
	}
	resolved := make([]entry, len(entries))
	for i, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if p, err := netip.ParsePrefix(e); err == nil {
			// An IPv4-mapped range (::ffff:a.b.c.d/n) means the IPv4 range, which is what a
			// connection to such an address uses.
			if p.Addr().Is4In6() {
				if p.Bits() < 96 {
					return nil, fmt.Errorf("%s is an IPv4-mapped range wider than the IPv4 space", e)
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			resolved[i].prefix = p.Masked()
			continue
		}
		if a, err := netip.ParseAddr(e); err == nil {
			if a.Zone() != "" {
				return nil, fmt.Errorf("address %q must not have a zone", e)
			}
			resolved[i].prefix = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
			continue
		}
		if !validHostname(e) {
			return nil, fmt.Errorf("%q must be a hostname, IP address or CIDR", e)
		}
		resolved[i].host = e
	}

	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lookups sync.WaitGroup
	for i := range resolved {
		result := &resolved[i]
		if result.host != "" {
			lookups.Go(func() {
				result.addrs, result.err = resolveHost(lookupCtx, result.host, lookup, min(time.Second, timeout/4))
			})
		}
	}
	lookups.Wait()

	var out []netip.Prefix
	for _, result := range resolved {
		if result.err != nil {
			if warn == nil || ctx.Err() != nil {
				return nil, result.err
			}
			warn(result.err)
			continue
		}
		if result.prefix.IsValid() {
			out = append(out, result.prefix)
		}
		for _, addr := range result.addrs {
			addr = addr.Unmap()
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return out, nil
}

func validHostname(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	// A string of digits and dots belongs to the IP address parser.
	if strings.Contains(host, ".") && strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func resolveHost(ctx context.Context, host string, lookup Lookup, retryInterval time.Duration) ([]netip.Addr, error) {
	for {
		addrs, err := lookup(ctx, host)
		if err == nil && len(addrs) > 0 {
			return addrs, nil
		}
		if ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(retryInterval):
				if ctx.Err() == nil {
					continue
				}
			}
		}
		if err == nil {
			err = fmt.Errorf("DNS returned no addresses")
		}
		return nil, fmt.Errorf("resolving %q, a destination for Zitadel: %w", host, err)
	}
}

// YAML renders the list as a Zitadel configuration file.
func YAML(list []netip.Prefix) string {
	var b strings.Builder
	b.WriteString("# Generated by zitadel-init (deny-list) at pod start.\nHTTPClient:\n  DenyList:\n")
	for _, p := range list {
		fmt.Fprintf(&b, "    - %q\n", p.String())
	}
	return b.String()
}
