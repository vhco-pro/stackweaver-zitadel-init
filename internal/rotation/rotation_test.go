// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package rotation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

var now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

type fakeTokens struct {
	pats           []PAT
	added          int
	removed        []string
	failAdd        bool
	emptyLists     int
	failRemove     bool
	removeAttempts int
	removeDeadline time.Time
}

func (f *fakeTokens) List(_ context.Context, userID string) ([]PAT, error) {
	if userID != "u1" {
		return nil, fmt.Errorf("unexpected user %q", userID)
	}
	if f.emptyLists > 0 {
		f.emptyLists--
		return nil, nil
	}
	return slices.Clone(f.pats), nil
}

func (f *fakeTokens) Add(_ context.Context, _ string, expires time.Time) (string, string, error) {
	if f.failAdd {
		return "", "", errors.New("add failed")
	}
	f.added++
	id := fmt.Sprintf("new-%d", f.added)
	f.pats = append(f.pats, PAT{ID: id, Created: now, Expires: expires})
	return id, "token-" + id, nil
}

func (f *fakeTokens) Remove(ctx context.Context, _, id string) error {
	f.removeAttempts++
	f.removeDeadline, _ = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.failRemove {
		return errors.New("temporarily unavailable")
	}
	f.removed = append(f.removed, id)
	f.pats = slices.DeleteFunc(f.pats, func(p PAT) bool { return p.ID == id })
	return nil
}

type fakeStore struct {
	data        map[string]string
	version     string
	conflict    bool
	readErr     error
	writeErr    error
	commitErr   bool // commit the write, then report writeErr anyway
	beforeWrite func()
	writes      int
}

func (f *fakeStore) Read() (map[string]string, string, error) { return f.data, f.version, f.readErr }

func (f *fakeStore) WriteIfUnchanged(version string, data map[string]string) (bool, error) {
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	if f.conflict || version != f.version {
		return true, nil
	}
	if f.writeErr != nil && !f.commitErr {
		return false, f.writeErr
	}
	f.writes++
	for k, v := range data {
		f.data[k] = v
	}
	f.version += "+"
	return false, f.writeErr
}

var spec = Spec{Name: "admin PAT", UserID: "u1", TokenKey: "admin-pat", IDKey: "admin-pat-id"}

func TestRotateReplacesALongLivedTokenWithoutAKnownID(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "old", Created: now.Add(-400 * day), Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}}}
	store := &fakeStore{data: map[string]string{"admin-pat": "token-old"}, version: "1"}
	res, err := Rotate(context.Background(), now, tokens, store, spec)
	if err != nil || !res {
		t.Fatalf("result = %+v, err = %v; want a rotation to token-new-1", res, err)
	}
	if store.data["admin-pat"] != "token-new-1" || store.data["admin-pat-id"] != "new-1" {
		t.Errorf("secret = %v", store.data)
	}
	if got := tokens.pats[1].Expires; got != now.Add(Lifetime) {
		t.Errorf("new token expires %v, want %v", got, now.Add(Lifetime))
	}
	if len(tokens.removed) != 0 {
		t.Errorf("removed %v: a replaced token is left to expire", tokens.removed)
	}
}

func TestRotateRenewsATokenWithFewerThan30DaysLeft(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "cur", Created: now.Add(-61 * day), Expires: now.Add(29 * day)}}}
	store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "cur"}, version: "1"}
	res, err := Rotate(context.Background(), now, tokens, store, spec)
	if err != nil || !res {
		t.Fatalf("result = %+v, err = %v; want a rotation", res, err)
	}
}

func TestRotateLeavesATokenWithEnoughTimeLeftAndNeverRemovesOthers(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{
		{ID: "old", Created: now.Add(-100 * day), Expires: now.Add(10 * day)},
		{ID: "cur", Created: now.Add(-2 * day), Expires: now.Add(88 * day)},
	}}
	store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "cur"}, version: "1"}
	res, err := Rotate(context.Background(), now, tokens, store, spec)
	if err != nil || res || store.writes != 0 || len(tokens.removed) != 0 {
		t.Fatalf("result = %+v, writes = %d, removed = %v, err = %v; want nothing done", res, store.writes, tokens.removed, err)
	}
}

func TestRotateRotatesWhenTheStoredIDIsGone(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "other", Created: now.Add(-day), Expires: now.Add(80 * day)}}}
	store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "deleted"}, version: "1"}
	res, err := Rotate(context.Background(), now, tokens, store, spec)
	if err != nil || !res {
		t.Fatalf("result = %+v, err = %v; want a rotation", res, err)
	}
}

func TestRotateRetriesAConflictUnlessTheSamePATWasRenewed(t *testing.T) {
	login := Spec{Name: "login PAT", UserID: "u1", TokenKey: "login-token", IDKey: "login-id", RevisionKey: "revision"}
	for _, tc := range []struct {
		name    string
		updates map[string]string
		readErr error
		retry   bool
	}{
		{name: "metadata edit", retry: true},
		{name: "admin PAT renewed", updates: map[string]string{spec.TokenKey: "admin-new", spec.IDKey: "admin-new-id"}, retry: true},
		{name: "replacement ID without token", updates: map[string]string{login.IDKey: "different"}, retry: true},
		{name: "reread unavailable", readErr: errors.New("unavailable"), retry: true},
		{name: "login PAT renewed", updates: map[string]string{
			login.TokenKey: "winner", login.IDKey: "winner-id", login.RevisionKey: "20261222T120000.000000000Z-winner-id",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokens := &fakeTokens{pats: []PAT{{ID: "old", Expires: now.Add(-day)}}}
			store := &fakeStore{data: map[string]string{login.TokenKey: "token-old", login.IDKey: "old"}, version: "1"}
			store.beforeWrite = func() {
				for key, value := range tc.updates {
					store.data[key] = value
				}
				store.version = "2"
				store.readErr = tc.readErr
			}
			rotated, err := Rotate(t.Context(), now, tokens, store, login)
			if rotated || (err != nil) != tc.retry {
				t.Errorf("rotated = %v, err = %v, want retry = %v", rotated, err, tc.retry)
			}
			if !slices.Equal(tokens.removed, []string{"new-1"}) {
				t.Errorf("removed %v, want only the unstored candidate new-1", tokens.removed)
			}
		})
	}
}

func TestRotateKeepsTheCandidateAfterAnAmbiguousWrite(t *testing.T) {
	for _, committed := range []bool{true, false} {
		tokens := &fakeTokens{pats: []PAT{{ID: "old", Created: now.Add(-80 * day), Expires: now.Add(5 * day)}}}
		store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "old"}, version: "1", writeErr: errors.New("timeout"), commitErr: committed}
		res, err := Rotate(context.Background(), now, tokens, store, spec)
		if committed && (err != nil || !res) {
			t.Errorf("committed: result = %+v, err = %v; want the stored rotation", res, err)
		}
		if !committed && err == nil {
			t.Error("uncommitted: no error")
		}
		if len(tokens.removed) != 0 {
			t.Errorf("committed=%t: removed %v; an ambiguous write never removes the candidate", committed, tokens.removed)
		}
	}
}

func TestRotateKeepsTheOldTokenWhenAddFails(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "old", Created: now.Add(-80 * day), Expires: now.Add(5 * day)}}, failAdd: true}
	store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "old"}, version: "1"}
	if _, err := Rotate(context.Background(), now, tokens, store, spec); err == nil {
		t.Fatal("a failed Add returned no error")
	}
	if store.data["admin-pat"] != "t" {
		t.Errorf("secret %v changed", store.data)
	}
}

func TestRotatePublishesARevision(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "old", Created: now.Add(-80 * day), Expires: now.Add(5 * day)}}}
	store := &fakeStore{data: map[string]string{"t": "x", "i": "old"}, version: "1"}
	res, err := Rotate(context.Background(), now, tokens, store, Spec{Name: "login PAT", UserID: "u1", TokenKey: "t", IDKey: "i", RevisionKey: "rev"})
	if err != nil || !res || store.data["rev"] != "20261222T120000.000000000Z-new-1" {
		t.Fatalf("result = %+v, secret = %v, err = %v", res, store.data, err)
	}
}

func TestDue(t *testing.T) {
	cases := []struct {
		left time.Duration
		want bool
	}{
		{29 * day, true}, {30 * day, false}, {90 * day, false}, {91 * day, false}, {92 * day, true}, {-day, true},
	}
	for _, c := range cases {
		if got := Due(now, now.Add(c.left)); got != c.want {
			t.Errorf("Due with %v left = %t, want %t", c.left, got, c.want)
		}
	}
}

func TestRotateNeverRemovesAReplacedLongLivedToken(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{
		{ID: "legacy", Created: now.Add(-400 * day), Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "cur", Created: now.Add(-30 * day), Expires: now.Add(60 * day)},
	}}
	store := &fakeStore{data: map[string]string{"admin-pat": "t", "admin-pat-id": "cur"}, version: "1"}
	if _, err := Rotate(context.Background(), now, tokens, store, spec); err != nil || len(tokens.removed) != 0 {
		t.Fatalf("removed %v, err %v: a replaced token may still be in use", tokens.removed, err)
	}
}

var firstInstanceExpiry = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func TestReplaceBootstrapWaitsForTheTokenProjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tokens := &fakeTokens{emptyLists: 1, pats: []PAT{
			{ID: "boot", Expires: firstInstanceExpiry},
			{ID: "other", Expires: now.Add(80 * day)},
		}}
		for _, stale := range []string{"", "stale"} {
			tokens.emptyLists = 1
			store := &fakeStore{data: map[string]string{"admin-pat": stale}}
			if err := ReplaceBootstrap(ctx, now, tokens, store, spec, stale); err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprintf("new-%d", tokens.added)
			if store.data[BootstrapIDKey] != "boot" || store.data[spec.IDKey] != id || store.data[spec.TokenKey] != "token-"+id {
				t.Fatalf("exchange stored the wrong admin PAT or bootstrap ID")
			}
		}
		if len(tokens.removed) != 0 {
			t.Fatalf("removed %v before adopting the replacement", tokens.removed)
		}
	})
}

func TestReplaceBootstrapLeavesAPATAnotherRunStored(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "boot", Expires: firstInstanceExpiry}}}
	store := &fakeStore{data: map[string]string{"admin-pat": "other", "admin-pat-id": "x"}, version: "1"}
	err := ReplaceBootstrap(t.Context(), now, tokens, store, spec, "")
	if err != nil || store.writes != 0 || tokens.added != 0 || len(tokens.removed) != 0 {
		t.Fatalf("writes = %d, added = %d, removed = %v, error = %v; want no changes", store.writes, tokens.added, tokens.removed, err)
	}
}

func TestReplaceBootstrapKeepsTheBootstrapWhenTheWriteFails(t *testing.T) {
	tokens := &fakeTokens{pats: []PAT{{ID: "boot", Expires: firstInstanceExpiry}}}
	store := &fakeStore{data: map[string]string{}, version: "1", conflict: true}
	if err := ReplaceBootstrap(t.Context(), now, tokens, store, spec, ""); err == nil {
		t.Fatal("a refused write returned no error")
	}
	if !slices.Equal(tokens.removed, []string{"new-1"}) {
		t.Errorf("removed %v, want only the refused new-1", tokens.removed)
	}
}

func TestReplaceBootstrapRetainsTokensWhenTheExpiryIsAmbiguous(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		tokens := &fakeTokens{pats: []PAT{{ID: "bootstrap", Expires: firstInstanceExpiry}, {ID: "another-pat", Expires: firstInstanceExpiry}}}
		store := &fakeStore{data: map[string]string{}}
		if err := ReplaceBootstrap(ctx, now, tokens, store, spec, ""); err == nil || tokens.added != 0 || len(tokens.removed) != 0 {
			t.Fatalf("error = %v, added = %d, removed = %v; want no changes", err, tokens.added, tokens.removed)
		}
	})
}

func TestRetireBootstrapResumesAfterARemovalError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		tokens := &fakeTokens{failRemove: true, pats: []PAT{{ID: "boot", Expires: firstInstanceExpiry}}}
		store := &fakeStore{data: map[string]string{}}
		if err := ReplaceBootstrap(ctx, now, tokens, store, spec, ""); err != nil {
			t.Fatal(err)
		}
		if err := RetireBootstrap(t.Context(), tokens, store, spec, "bootstrap-token"); err == nil {
			t.Fatal("cleanup accepted the bootstrap token")
		}
		if err := RetireBootstrap(ctx, tokens, store, spec, "token-new-1"); err == nil || store.data[BootstrapIDKey] != "boot" || tokens.removeAttempts < 2 {
			t.Fatalf("pending bootstrap ID = %q, attempts = %d, err = %v; want retries and a retained marker", store.data[BootstrapIDKey], tokens.removeAttempts, err)
		}

		tokens.failRemove = false
		if err := RetireBootstrap(t.Context(), tokens, store, spec, "token-new-1"); err != nil {
			t.Fatal(err)
		}
		if store.data[BootstrapIDKey] != "" || !slices.Equal(tokens.removed, []string{"boot"}) {
			t.Fatalf("marker = %q, removed = %v; want only boot removed and the marker cleared", store.data[BootstrapIDKey], tokens.removed)
		}
	})
}

func TestTokenPublicationCleansUpRefusedCandidates(t *testing.T) {
	for _, exchange := range []bool{false, true} {
		t.Run(fmt.Sprintf("bootstrap=%t", exchange), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				tokens := &fakeTokens{pats: []PAT{{ID: "boot", Expires: firstInstanceExpiry}}}
				store := &fakeStore{
					data:        map[string]string{spec.TokenKey: "current"},
					writeErr:    ErrWriteRejected,
					beforeWrite: func() { <-ctx.Done() },
				}
				var err error
				if exchange {
					err = ReplaceBootstrap(ctx, now, tokens, store, spec, "current")
				} else {
					_, err = Rotate(ctx, now, tokens, store, spec)
				}
				if !errors.Is(err, ErrWriteRejected) || !slices.Equal(tokens.removed, []string{"new-1"}) {
					t.Fatalf("error = %v, removed = %v, want a refusal and cleanup of new-1 after the check deadline", err, tokens.removed)
				}
				if left := time.Until(tokens.removeDeadline); left <= 0 || left > 5*time.Second {
					t.Fatalf("cleanup deadline has %v left, want a fresh budget of at most five seconds", left)
				}
				if store.data[spec.TokenKey] != "current" {
					t.Fatal("refusal changed the stored token")
				}
			})
		})
	}
}
