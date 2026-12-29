// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/output"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
)

func TestRotationRetriesAtTheNextIdleCheck(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	r := tokenRotator{now: func() time.Time { return now }}
	var lastSuccess time.Time
	calls := 0
	check := func() error {
		calls++
		if calls == 1 {
			return errors.New("admin PAT is not ready")
		}
		return nil
	}

	if err := r.checkRotation(&lastSuccess, check); err == nil {
		t.Fatal("the initial check should report the authentication error")
	}
	now = now.Add(handoffInterval)
	if err := r.checkRotation(&lastSuccess, check); err != nil || calls != 2 {
		t.Fatalf("idle check called rotation %d times, err = %v; want a second attempt", calls, err)
	}
	now = now.Add(handoffInterval)
	if err := r.checkRotation(&lastSuccess, check); err != nil || calls != 2 {
		t.Fatalf("idle check after success called rotation %d times, err = %v", calls, err)
	}
}

type firstBootClient struct {
	rotation.Tokens
}

func (firstBootClient) MyUserID(context.Context) (string, error) {
	return "", errors.New("admin PAT is not ready")
}

type firstBootStore struct {
	data map[string]string
}

func (s firstBootStore) Read() (map[string]string, string, error) { return s.data, "1", nil }

func (s firstBootStore) WriteIfUnchanged(_ string, data map[string]string) (bool, error) {
	for k, v := range data {
		s.data[k] = v
	}
	return false, nil
}

func TestStoreFirstBootPATKeepsTheExchangePending(t *testing.T) {
	t.Setenv("K8S_POD_NAME", "")
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	for _, tc := range []struct {
		name, initial, id, stale, wantToken, wantID, wantPending string
	}{
		{"fallback", "stale", "stale-id", "stale", "bootstrap", "", rotation.BootstrapPending},
		{"another run stored a token", "replacement", "id", "stale", "replacement", "id", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]string{"admin-pat": tc.initial, "admin-pat-id": tc.id}
			r := tokenRotator{store: firstBootStore{data: data}, now: time.Now}
			if err := r.storeFirstBootPAT(firstBootClient{}, "bootstrap", tc.stale); err != nil {
				t.Fatal(err)
			}
			if data["admin-pat"] != tc.wantToken || data["admin-pat-id"] != tc.wantID || data[rotation.BootstrapIDKey] != tc.wantPending {
				t.Fatal("fallback stored the wrong admin PAT, ID or pending marker")
			}
		})
	}
}

type rotationTestClient struct {
	rotationClient
	list          func(context.Context, string) ([]rotation.PAT, error)
	add           func(string) (string, string, error)
	remove        func(string, string) error
	closed        bool
	authenticated bool
	waitForAuth   bool
}

func (c *rotationTestClient) MyUserID(ctx context.Context) (string, error) {
	if c.closed {
		return "", errors.New("admin client is closed")
	}
	if c.waitForAuth {
		<-ctx.Done()
	}
	c.authenticated = ctx.Err() == nil
	return "admin", ctx.Err()
}

func (c *rotationTestClient) LoginServiceUserID(ctx context.Context) (string, error) {
	return "login", ctx.Err()
}

func (c *rotationTestClient) List(ctx context.Context, user string) ([]rotation.PAT, error) {
	return c.list(ctx, user)
}

func (c *rotationTestClient) Add(_ context.Context, user string, _ time.Time) (string, string, error) {
	return c.add(user)
}

func (c *rotationTestClient) Remove(ctx context.Context, user, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.remove(user, id)
}

func (c *rotationTestClient) Close() error {
	c.closed = true
	return nil
}

func TestRotateResumesPendingBootstrap(t *testing.T) {
	bootstrapExpiry := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		pats         []rotation.PAT
		wantRemoval  bool
		wantError    bool
		wantPending  bool
		adminTimeout bool
	}{
		{name: "admin timeout", wantError: true, adminTimeout: true},
		{name: "exchange", pats: []rotation.PAT{{ID: "bootstrap-id", Expires: bootstrapExpiry}}, wantRemoval: true},
		{name: "recovery", pats: []rotation.PAT{{ID: "manual-id", Expires: now.Add(rotation.Lifetime)}}, wantPending: true},
		{name: "ambiguous expiry", pats: []rotation.PAT{
			{ID: "bootstrap-id", Expires: bootstrapExpiry},
			{ID: "other-id", Expires: bootstrapExpiry},
		}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
			t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
			t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN", "login-service-user-token")
			t.Setenv("K8S_KEY_LOGIN_SERVICE_USER_TOKEN_ID", "login-service-user-token-id")
			synctest.Test(t, func(t *testing.T) {
				data := map[string]string{
					"admin-pat":              "current",
					rotation.BootstrapIDKey:  rotation.BootstrapPending,
					output.LoginTokenKey():   "login-token",
					output.LoginTokenIDKey(): "login-id",
				}
				loginChecked, removed := false, false
				list := func(ctx context.Context, user string) ([]rotation.PAT, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if user == "login" {
						loginChecked = true
						return []rotation.PAT{{ID: "login-id", Expires: now.Add(rotation.Lifetime)}}, nil
					}
					return tc.pats, nil
				}
				current := &rotationTestClient{list: list, waitForAuth: tc.adminTimeout, add: func(user string) (string, string, error) {
					if user != "admin" {
						t.Fatalf("creating unexpected token for %s", user)
					}
					return "replacement-id", "replacement", nil
				}}
				current.remove = func(_, _ string) error {
					t.Fatal("removal used the initial client")
					return nil
				}
				next := &rotationTestClient{list: list}
				next.remove = func(user, id string) error {
					if user != "admin" || id != "bootstrap-id" || !current.closed || !next.authenticated {
						t.Fatalf("unexpected removal of %s for %s before client handoff", id, user)
					}
					removed = true
					return nil
				}
				r := tokenRotator{
					store: firstBootStore{data: data}, now: func() time.Time { return now },
					newClient: func(token string) (rotationClient, error) {
						if token != "replacement" {
							t.Fatal("opening client with unexpected token")
						}
						return next, nil
					},
				}
				client, token, err := r.rotate(t.Context(), current, "current")
				if !loginChecked {
					t.Error("login PAT was not checked")
				}
				if tc.wantError {
					if err == nil || removed || data[rotation.BootstrapIDKey] != rotation.BootstrapPending {
						t.Fatalf("pending exchange returned %v, removed = %t, marker = %q", err, removed, data[rotation.BootstrapIDKey])
					}
					return
				}
				if client != next || token != "replacement" || data["admin-pat-id"] != "replacement-id" {
					t.Fatalf("replacement was not published and adopted, err = %v", err)
				}
				wantMarker := ""
				if tc.wantPending {
					wantMarker = rotation.BootstrapPending
				}
				if removed != tc.wantRemoval || data[rotation.BootstrapIDKey] != wantMarker || (err != nil) != tc.wantPending {
					t.Fatalf("removed = %t, marker = %q, err = %v", removed, data[rotation.BootstrapIDKey], err)
				}
			})
		})
	}
}

func TestRotateRetiresBootstrapAfterTheInitialListWindow(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		data := map[string]string{
			"admin-pat":             "bootstrap",
			rotation.BootstrapIDKey: rotation.BootstrapPending,
		}
		issued := false
		list := func(context.Context, string) ([]rotation.PAT, error) {
			var pats []rotation.PAT
			if issued {
				pats = append(pats, rotation.PAT{ID: "replacement-id", Expires: start.Add(rotation.Lifetime)})
			}
			if time.Since(start) > tokenCheckTimeout {
				pats = append(pats, rotation.PAT{
					ID: "bootstrap-id", Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
				})
			}
			return pats, nil
		}
		bootstrap := &rotationTestClient{list: list, add: func(string) (string, string, error) {
			issued = true
			return "replacement-id", "replacement", nil
		}}
		removed := false
		next := &rotationTestClient{list: list, add: func(string) (string, string, error) {
			t.Fatal("the current replacement was still valid")
			return "", "", nil
		}}
		next.remove = func(user, id string) error {
			if user != "admin" || id != "bootstrap-id" || !next.authenticated || data[rotation.BootstrapIDKey] != id {
				t.Fatalf("unexpected removal of %s for %s", id, user)
			}
			removed = true
			return nil
		}
		r := tokenRotator{store: firstBootStore{data: data}, now: time.Now, newClient: func(token string) (rotationClient, error) {
			if token != "replacement" {
				t.Fatal("opening client with unexpected token")
			}
			return next, nil
		}}

		ctx, cancel := context.WithTimeout(t.Context(), tokenCheckTimeout)
		client, token, err := r.rotateAdmin(ctx, bootstrap, "bootstrap")
		cancel()
		if client != next || token != "replacement" || data["admin-pat-id"] != "replacement-id" {
			t.Fatalf("the replacement was not stored and adopted, err = %v", err)
		}
		if data[rotation.BootstrapIDKey] == "" || removed {
			t.Fatalf("marker = %q, removed = %t with the bootstrap still missing from the list", data[rotation.BootstrapIDKey], removed)
		}

		time.Sleep(handoffInterval)
		if _, _, err := r.rotateAdmin(t.Context(), client, token); err != nil {
			t.Fatal(err)
		}
		if data[rotation.BootstrapIDKey] != "" || !removed {
			t.Fatalf("marker = %q, removed = %t after the bootstrap appeared", data[rotation.BootstrapIDKey], removed)
		}
	})
}

func TestRotateRenewsAdminWhileBootstrapRemovalFails(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		now := time.Now()
		data := map[string]string{
			"admin-pat":             "current",
			"admin-pat-id":          "current-id",
			rotation.BootstrapIDKey: "bootstrap-id",
		}
		unavailable := errors.New("removing the PAT: temporarily unavailable")
		currentAttempts, nextAttempts := 0, 0
		current := &rotationTestClient{
			list: func(context.Context, string) ([]rotation.PAT, error) {
				return []rotation.PAT{{ID: "current-id", Expires: now.Add(24 * time.Hour)}}, nil
			},
			add: func(string) (string, string, error) { return "next-id", "next", nil },
			remove: func(_, _ string) error {
				currentAttempts++
				return unavailable
			},
		}
		next := &rotationTestClient{}
		next.remove = func(user, id string) error {
			if user != "admin" || id != "bootstrap-id" || !current.closed || !next.authenticated {
				t.Fatalf("unexpected removal of %s for %s before publishing and adopting the renewal", id, user)
			}
			nextAttempts++
			return unavailable
		}
		r := tokenRotator{store: firstBootStore{data: data}, now: time.Now, newClient: func(token string) (rotationClient, error) {
			if token != "next" {
				t.Fatal("opening client with unexpected token")
			}
			return next, nil
		}}

		client, token, err := r.rotateAdmin(ctx, current, "current")
		if client != next || token != "next" || data["admin-pat"] != "next" || data["admin-pat-id"] != "next-id" {
			t.Fatalf("the expiring admin PAT was not renewed, err = %v", err)
		}
		if !errors.Is(err, unavailable) || data[rotation.BootstrapIDKey] != "bootstrap-id" || nextAttempts < 2 || currentAttempts != 0 {
			t.Fatalf("marker = %q, old attempts = %d, new attempts = %d, err = %v", data[rotation.BootstrapIDKey], currentAttempts, nextAttempts, err)
		}
	})
}

func TestRotateAttemptsBootstrapRetirementWhenAdminRenewalFails(t *testing.T) {
	t.Setenv("K8S_KEY_ADMIN_PAT", "admin-pat")
	t.Setenv("K8S_KEY_ADMIN_PAT_ID", "admin-pat-id")
	renewalErr := errors.New("renewal unavailable")
	removalErr := errors.New("removal unavailable")
	for _, tt := range []struct {
		name        string
		listErr     error
		listTimeout bool
		removeErr   error
	}{
		{name: "listing fails", listErr: renewalErr},
		{name: "listing times out", listErr: context.DeadlineExceeded, listTimeout: true},
		{name: "creation fails"},
		{name: "renewal and removal fail", listErr: renewalErr, removeErr: removalErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				data := map[string]string{
					"admin-pat":             "current",
					"admin-pat-id":          "current-id",
					rotation.BootstrapIDKey: "bootstrap-id",
				}
				current := &rotationTestClient{
					list: func(ctx context.Context, user string) ([]rotation.PAT, error) {
						if user == "login" {
							return []rotation.PAT{{ID: "login-id", Expires: time.Now().Add(rotation.Lifetime)}}, nil
						}
						if tt.listTimeout {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, tt.listErr
					},
					add: func(string) (string, string, error) { return "", "", renewalErr },
				}
				data[output.LoginTokenKey()] = "login"
				data[output.LoginTokenIDKey()] = "login-id"
				r := tokenRotator{store: firstBootStore{data: data}, now: time.Now}
				attempted := false
				current.remove = func(user, id string) error {
					if user != "admin" || id != "bootstrap-id" || !current.authenticated || current.closed {
						t.Fatalf("unexpected removal of %s for %s", id, user)
					}
					attempted = true
					return tt.removeErr
				}

				client, token, err := r.rotate(t.Context(), current, "current")
				if !attempted {
					t.Fatalf("bootstrap removal was skipped after renewal error: %v", err)
				}
				wantRenewal := renewalErr
				if tt.listErr != nil {
					wantRenewal = tt.listErr
				}
				if !errors.Is(err, wantRenewal) || (tt.removeErr != nil && !errors.Is(err, tt.removeErr)) {
					t.Fatalf("rotation error = %v, want renewal error %v and removal error %v", err, wantRenewal, tt.removeErr)
				}
				wantMarker := ""
				if tt.removeErr != nil {
					wantMarker = "bootstrap-id"
				}
				if client != current || token != "current" || data["admin-pat"] != "current" ||
					data["admin-pat-id"] != "current-id" || data[rotation.BootstrapIDKey] != wantMarker {
					t.Fatalf("bootstrap marker = %q, want %q with the original replacement still active", data[rotation.BootstrapIDKey], wantMarker)
				}
			})
		})
	}
}
