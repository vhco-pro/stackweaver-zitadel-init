// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

// Package rotation renews the personal access tokens (PATs) in the Zitadel Secret.
// A replacement and its ID are stored in one conditional write. Rotated tokens
// remain usable for current consumers until their expiry.
package rotation

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// Lifetime is how long a new token lives.
	Lifetime = 90 * 24 * time.Hour
	// RenewBefore is how long before its expiry a token is replaced.
	RenewBefore = 30 * 24 * time.Hour
	// lifetimeSlack lets a token created a little before "now" by another rotator count as new.
	lifetimeSlack = 24 * time.Hour
)

// PAT is one personal access token of a user.
type PAT struct {
	ID               string
	Created, Expires time.Time
}

// Tokens manages a user's personal access tokens in Zitadel.
type Tokens interface {
	List(ctx context.Context, userID string) ([]PAT, error)
	Add(ctx context.Context, userID string, expires time.Time) (id, token string, err error)
	Remove(ctx context.Context, userID, id string) error
}

// ErrWriteRejected indicates the store refused a write without applying it.
var ErrWriteRejected = errors.New("Secret write rejected")

// Store is the Secret the token is kept in.
type Store interface {
	// Read returns the Secret's values and a version that changes on every write.
	Read() (data map[string]string, version string, err error)
	// WriteIfUnchanged writes data when the Secret is still at version, and reports a conflict
	// when it is not. A definite refusal wraps ErrWriteRejected.
	WriteIfUnchanged(version string, data map[string]string) (conflict bool, err error)
}

// Spec names one rotated token: its owner and the Secret keys of the token and its ID.
type Spec struct {
	Name            string
	UserID          string
	TokenKey, IDKey string
	// RevisionKey, when set, is written with a new credentials revision together with the token
	// and its ID, in the same conditional write.
	RevisionKey string
}

// Due reports whether a token expiring at expires must be replaced at now: fewer than
// RenewBefore left, or more than Lifetime, which marks a token from before rotation.
func Due(now, expires time.Time) bool {
	left := expires.Sub(now)
	return left < RenewBefore || left > Lifetime+lifetimeSlack
}

// Rotate replaces a token when it is due, when its ID is absent from the Secret, or when Zitadel
// no longer lists the ID.
func Rotate(ctx context.Context, now time.Time, tokens Tokens, store Store, spec Spec) (bool, error) {
	data, version, err := store.Read()
	if err != nil {
		return false, fmt.Errorf("reading the Secret for the %s: %w", spec.Name, err)
	}
	pats, err := tokens.List(ctx, spec.UserID)
	if err != nil {
		return false, fmt.Errorf("listing the tokens of the %s: %w", spec.Name, err)
	}
	var current *PAT
	previousID, previousToken := data[spec.IDKey], data[spec.TokenKey]
	if previousID != "" {
		for i := range pats {
			if pats[i].ID == previousID {
				current = &pats[i]
			}
		}
	}

	if current != nil && previousToken != "" && !Due(now, current.Expires) {
		return false, nil
	}

	id, token, err := tokens.Add(ctx, spec.UserID, now.Add(Lifetime))
	if err != nil {
		return false, fmt.Errorf("creating a new %s: %w", spec.Name, err)
	}
	publish := map[string]string{spec.TokenKey: token, spec.IDKey: id}
	if spec.RevisionKey != "" {
		publish[spec.RevisionKey] = now.UTC().Format("20060102T150405.000000000Z") + "-" + id
	}
	conflict, err := store.WriteIfUnchanged(version, publish)
	if errors.Is(err, ErrWriteRejected) {
		removeUnstored(ctx, tokens, spec, id)
		return false, fmt.Errorf("storing the new %s: %w", spec.Name, err)
	}
	if err != nil {
		// Read back the stored token after an uncertain write. Keep the candidate because
		// the write may still land. An unused candidate expires on its own.
		after, _, rerr := store.Read()
		if rerr != nil || after[spec.IDKey] != id {
			return false, fmt.Errorf("storing the new %s: %w (it is kept and expires if it was not stored)", spec.Name, err)
		}
		fmt.Printf("ℹ️  The %s write reported %v but was stored\n", spec.Name, err)
		conflict = false
	}
	if conflict {
		removeUnstored(ctx, tokens, spec, id)
		after, _, err := store.Read()
		if err != nil {
			return false, fmt.Errorf("rereading the Secret after a conflict for the %s: %w", spec.Name, err)
		}
		storedID, storedToken := after[spec.IDKey], after[spec.TokenKey]
		if storedID == "" || storedID == previousID ||
			storedToken == "" || storedToken == previousToken {
			return false, fmt.Errorf("storing the new %s: the Secret changed without renewing this token", spec.Name)
		}
		fmt.Printf("ℹ️  The %s was rotated by another run meanwhile\n", spec.Name)
		return false, nil
	}
	fmt.Printf("✅ Rotated the %s; it expires %s\n", spec.Name, now.Add(Lifetime).Format(time.DateOnly))
	return true, nil
}

// removeUnstored removes a new token the Secret refused, which nothing holds.
func removeUnstored(ctx context.Context, tokens Tokens, spec Spec, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := tokens.Remove(ctx, spec.UserID, id); err != nil {
		fmt.Printf("⚠️  Could not remove the unused %s %s: %v\n", spec.Name, id, err)
	}
}

const (
	// BootstrapIDKey holds the ID awaiting retirement, or BootstrapPending until
	// Zitadel lists that ID. A stored admin PAT ID records that it has been exchanged.
	BootstrapIDKey   = "bootstrap-admin-pat-id"
	BootstrapPending = "pending"
)

// Matches FirstInstance.Org.Machine.Pat.ExpirationDate in the Helm chart.
var bootstrapExpiry = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

var errBootstrapMissing = errors.New("no token has the FirstInstance expiry")

// ResumeBootstrap exchanges the pending PAT after the stored token authenticates.
// The replacement can be stored before the bootstrap ID is visible.
func ResumeBootstrap(ctx context.Context, now time.Time, tokens Tokens, store Store, spec Spec, activeToken string) error {
	return replaceBootstrap(ctx, now, tokens, store, spec, activeToken, true)
}

// ReplaceBootstrap exchanges the FirstInstance PAT for a Lifetime token.
// It records the bootstrap ID with the replacement so cleanup can resume after a restart.
func ReplaceBootstrap(ctx context.Context, now time.Time, tokens Tokens, store Store, spec Spec, stale string) error {
	return replaceBootstrap(ctx, now, tokens, store, spec, stale, false)
}

func replaceBootstrap(ctx context.Context, now time.Time, tokens Tokens, store Store, spec Spec, stale string, resume bool) error {
	data, version, err := store.Read()
	if err != nil {
		return fmt.Errorf("reading the Secret for the %s: %w", spec.Name, err)
	}
	listCtx := ctx
	if resume {
		if data[BootstrapIDKey] != BootstrapPending || data[spec.IDKey] != "" || stale == "" || data[spec.TokenKey] != stale {
			return fmt.Errorf("exchanging the bootstrap %s: the Secret changed meanwhile", spec.Name)
		}
		// Reserve time in the admin check for publishing and authenticating the replacement.
		var cancel context.CancelFunc
		listCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	} else if cur := data[spec.TokenKey]; cur != "" && cur != stale {
		return nil
	}
	var bootstrapID string
	err = retryBootstrap(listCtx, func() error {
		var err error
		bootstrapID, err = findBootstrapID(listCtx, tokens, spec)
		return err
	})
	if err != nil {
		if !resume || !errors.Is(err, errBootstrapMissing) || ctx.Err() != nil {
			return err
		}
		bootstrapID = BootstrapPending
	}
	id, token, err := tokens.Add(ctx, spec.UserID, now.Add(Lifetime))
	if err != nil {
		return fmt.Errorf("creating a new %s: %w", spec.Name, err)
	}
	conflict, err := store.WriteIfUnchanged(version, map[string]string{
		spec.TokenKey: token, spec.IDKey: id, BootstrapIDKey: bootstrapID,
	})
	if err != nil {
		if errors.Is(err, ErrWriteRejected) {
			removeUnstored(ctx, tokens, spec, id)
		}
		return fmt.Errorf("storing the new %s: %w", spec.Name, err)
	}
	if conflict {
		removeUnstored(ctx, tokens, spec, id)
		return fmt.Errorf("storing the new %s: the Secret changed meanwhile", spec.Name)
	}
	expires := now.Add(Lifetime).Format(time.DateOnly)
	if bootstrapID == BootstrapPending {
		fmt.Printf("✅ Rotated the %s. It expires %s. Waiting for Zitadel to list the bootstrap PAT\n", spec.Name, expires)
	} else {
		fmt.Printf("✅ Exchanged the bootstrap %s for one expiring %s\n", spec.Name, expires)
	}
	return nil
}

func findBootstrapID(ctx context.Context, tokens Tokens, spec Spec) (string, error) {
	pats, err := tokens.List(ctx, spec.UserID)
	if err != nil {
		return "", fmt.Errorf("listing the tokens of the %s: %w", spec.Name, err)
	}
	var id string
	for _, pat := range pats {
		if !pat.Expires.Equal(bootstrapExpiry) {
			continue
		}
		if id != "" {
			return "", fmt.Errorf("identifying the bootstrap %s: multiple tokens have the FirstInstance expiry", spec.Name)
		}
		id = pat.ID
	}
	if id == "" {
		return "", fmt.Errorf("identifying the bootstrap %s: %w", spec.Name, errBootstrapMissing)
	}
	return id, nil
}

// RetireBootstrap identifies and removes the FirstInstance PAT once the caller authenticates
// with its stored replacement. The marker is cleared only after removal succeeds.
func RetireBootstrap(ctx context.Context, tokens Tokens, store Store, spec Spec, activeToken string) error {
	data, version, err := store.Read()
	if err != nil {
		return fmt.Errorf("reading the Secret for the %s: %w", spec.Name, err)
	}
	id := data[BootstrapIDKey]
	if id == "" || (id == BootstrapPending && data[spec.IDKey] == "") {
		return nil
	}
	if data[spec.TokenKey] != activeToken || data[spec.IDKey] == "" || data[spec.IDKey] == id {
		return fmt.Errorf("retiring the bootstrap %s: waiting for the stored replacement", spec.Name)
	}
	if id == BootstrapPending {
		id, err = findBootstrapID(ctx, tokens, spec)
		if err != nil {
			return err
		}
		if id == data[spec.IDKey] {
			return fmt.Errorf("identifying the bootstrap %s: the matching token is the stored replacement", spec.Name)
		}
		// Record the ID before removing it so a failed removal or marker clear can be retried.
		conflict, err := store.WriteIfUnchanged(version, map[string]string{BootstrapIDKey: id})
		if err != nil {
			return fmt.Errorf("recording the bootstrap %s ID: %w", spec.Name, err)
		}
		if conflict {
			return fmt.Errorf("recording the bootstrap %s ID: the Secret changed meanwhile", spec.Name)
		}
		data, version, err = store.Read()
		if err != nil {
			return fmt.Errorf("reading the Secret for the %s: %w", spec.Name, err)
		}
		if data[BootstrapIDKey] != id || data[spec.TokenKey] != activeToken || data[spec.IDKey] == "" || data[spec.IDKey] == id {
			return fmt.Errorf("retiring the bootstrap %s: the Secret changed meanwhile", spec.Name)
		}
	}
	if err := retryBootstrap(ctx, func() error { return tokens.Remove(ctx, spec.UserID, id) }); err != nil {
		return fmt.Errorf("removing the bootstrap %s: %w", spec.Name, err)
	}
	conflict, err := store.WriteIfUnchanged(version, map[string]string{BootstrapIDKey: ""})
	if err != nil {
		return fmt.Errorf("clearing the bootstrap %s marker: %w", spec.Name, err)
	}
	if conflict {
		return fmt.Errorf("clearing the bootstrap %s marker: the Secret changed meanwhile", spec.Name)
	}
	return nil
}

func retryBootstrap(ctx context.Context, attempt func() error) error {
	for {
		err := attempt()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
			if ctx.Err() != nil {
				return err
			}
		}
	}
}
