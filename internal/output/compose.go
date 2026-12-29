// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package output

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/config"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/dirlock"
	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/envfile"
)

// ComposeEnvWrittenMessage reports the file WriteComposeEnv updated, by the name it has where the
// user ran Compose: `.env` beside docker-compose.yml. Inside this container the same file is
// <PROJECT_ROOT>/deploy/.env, a path the user does not have.
func ComposeEnvWrittenMessage() string {
	return "✅ Updated the Zitadel keys in .env, beside your docker-compose.yml (other entries left as they were)"
}

// ComposeClosingMessage tells the user how the generated values reach services that were created
// before this run. Compose reads .env when it creates a container, so a restart is not enough;
// `docker compose up -d` recreates the services whose configuration changed.
func ComposeClosingMessage() string {
	return "Configuration written. Services that were already running before this run do not have the new values yet: apply them with `docker compose up -d`."
}

// ComposeRecreateAPIMessage tells the user how a running API gets a webhook signing key this run
// recovered. The API reads the keys when it starts, and `docker compose up -d` leaves a container
// alone whose configuration it worked out before this run wrote the key.
func ComposeRecreateAPIMessage() string {
	return "An API that was started without this key, or with an older one, gets it when you recreate it after this run: docker compose up -d --force-recreate api"
}

// BFFClient is the confidential client the API uses to complete browser sign-in. ClientSecret is
// empty when Zitadel did not return one (an app that already existed), and the writers then keep
// the stored secret.
type BFFClient struct {
	ClientID     string
	ClientSecret string
}

// composeBFFSecretKey is the deploy/.env key holding the BFF client secret.
const composeBFFSecretKey = "ZITADEL_BFF_CLIENT_SECRET"

// ComposeEnvPath is the file the Compose run keeps its generated values in:
// <PROJECT_ROOT>/deploy/.env, or ZITADEL_INIT_ENV_FILE when that names another path. A Compose
// slot (scripts/compose-slot.sh) uses the override to keep a slot's values outside the checkout.
func ComposeEnvPath(projectRoot string, getenv func(string) string) string {
	if p := strings.TrimSpace(getenv("ZITADEL_INIT_ENV_FILE")); p != "" {
		return p
	}
	return filepath.Join(projectRoot, "deploy", ".env")
}

// HasStoredComposeBFFSecret reports whether the env file already holds a BFF client secret, so an
// existing BFF app is not given a new secret on every run.
func HasStoredComposeBFFSecret(envPath string) bool {
	b, err := os.ReadFile(filepath.Clean(envPath))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, composeBFFSecretKey+"="); ok && v != "" {
			return true
		}
	}
	return false
}

// The deploy/.env keys holding the signing keys of the Zitadel Actions webhooks.
const (
	composeIDPSyncKey         = "ZITADEL_WEBHOOK_IDP_SYNC_KEY"
	composeComplementTokenKey = "ZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY" //nolint:gosec // G101: a variable name, not a credential
)

// MissingComposeWebhookKeys reports which webhook signing keys the env file does not hold. A file
// that exists and cannot be read is an error, never a missing key: a key may be renewed on this answer.
func MissingComposeWebhookKeys(envPath string) (idpSync, complementToken bool, err error) {
	b, err := os.ReadFile(filepath.Clean(envPath))
	if err != nil && !os.IsNotExist(err) {
		return false, false, fmt.Errorf("reading %s: %w", envPath, err)
	}
	stored := envfile.Generated(b)
	return stored[composeIDPSyncKey] == "", stored[composeComplementTokenKey] == "", nil
}

// renameFile is os.Rename, replaceable in tests to fail the last step of a write.
var renameFile = os.Rename

// UpdateComposeEnv sets managed KEY=value pairs in the env file and leaves every other line as it
// was. An empty value never replaces a stored one: Zitadel returns a secret only when it creates
// the object, so a run that finds the object existing passes "" and the stored secret stays.
//
// Each call is one atomic replace (a temporary file in the same directory, synced, then renamed
// over the original), so the provisioning flow can record every secret the moment Zitadel returns
// it, and a write that fails, or a run killed mid-write, leaves the previous file whole. The file
// keeps its permissions. Note the replace gives the file a new inode: a container that bind-mounts
// the file itself (not its directory) sees the version that existed when it started.
//
// It reads and writes under the lock export-secrets takes, so neither works on a file the other is
// changing.
func UpdateComposeEnv(envPath string, managed [][2]string) error {
	unlock, err := lockEnvDir(envPath)
	if err != nil {
		return err
	}
	defer unlock()
	return updateComposeEnvLocked(envPath, managed)
}

// lockDir is dirlock.Acquire, replaceable in tests by one of a file system without locks.
var lockDir = dirlock.Acquire

// lockEnvDir locks the directory of the env file, which it creates when it is missing. A file
// system that cannot lock is no reason to lose a secret Zitadel returns once: the run goes on.
func lockEnvDir(envPath string) (unlock func(), err error) {
	dir := filepath.Dir(envPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	unlock, err = lockDir(dir, dirlock.DefaultWait)
	if errors.Is(err, dirlock.ErrUnsupported) {
		fmt.Printf("⚠️  Writing .env without a lock (%v); do not run export-secrets at the same time\n", err)
		return func() {}, nil
	}
	return unlock, err
}

// updateComposeEnvLocked is UpdateComposeEnv for a caller that holds the lock.
func updateComposeEnvLocked(envPath string, managed [][2]string) error {
	existing, err := os.ReadFile(filepath.Clean(envPath))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading %s: %w", envPath, err)
	}
	stored := envfile.Generated(existing) // what the API reads, so that is what stays
	merged := make([][2]string, 0, len(managed))
	for _, kv := range managed {
		if kv[1] == "" && stored[kv[0]] != "" {
			kv[1] = stored[kv[0]]
		}
		merged = append(merged, kv)
	}
	return writeFileAtomic(envPath, []byte(mergeEnv(string(existing), merged)))
}

// writeFileAtomic replaces path. The caller holds the lock of its directory, which exists.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	mode := os.FileMode(0o644)
	if fi, statErr := os.Stat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating a temporary file beside %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", tmp.Name(), err)
	}
	if err = renameFile(tmp.Name(), path); err != nil {
		return fmt.Errorf("replacing %s: %w", path, err)
	}
	if d, openErr := os.Open(filepath.Clean(dir)); openErr == nil {
		_ = d.Sync() // make the rename durable; a failure here does not undo it
		_ = d.Close()
	}
	return nil
}

// WriteComposeEnv writes the full set of generated values to the Compose env file at the end of a
// run: the credentials (each already recorded as it was created, see UpdateComposeEnv) and the
// issuer, external host and TLS mode derived from zitadel-defaults.yaml under projectRoot.
func WriteComposeEnv(envPath, projectRoot, apiClientID, apiClientSecret, loginServiceToken, loginServiceUserID, idpSyncKey, complementTokenKey string, bff BFFClient) error {
	// Derive issuer URL from zitadel-defaults.yaml (ExternalDomain/Port/Secure)
	zitadelDefaults := config.LoadZitadelDefaults(projectRoot)
	issuerURL := config.ComputeIssuerURL(zitadelDefaults)
	fmt.Printf("ℹ️  Derived issuer URL from zitadel-defaults.yaml: %s\n", issuerURL)

	// External host for the auth-proxy's x-zitadel-instance-host forward - set to
	// the instance's ExternalDomain ALWAYS, including "localhost". On the bridge
	// network the api reaches Zitadel at `zitadel:8080`, so the request Host
	// (`zitadel:8080`) never matches a registered instance domain; Zitadel resolves
	// the instance from this header instead. It also makes Zitadel build IdP
	// callback URLs on the right domain.
	externalHost := zitadelDefaults.ExternalDomain

	// Zitadel's --tlsMode must agree with the issuer scheme: `external` (TLS
	// terminated by a proxy → https issuer over a plain-HTTP listener) when secure,
	// `disabled` (http issuer, http listener) for plain-localhost dev. docker-compose.yml
	// reads this as ${ZITADEL_TLS_MODE:-disabled} in the zitadel command.
	tlsMode := "disabled"
	if zitadelDefaults.ExternalSecure {
		tlsMode = "external"
	}

	unlock, err := lockEnvDir(envPath)
	if err != nil {
		return err
	}
	defer unlock()
	existing, _ := os.ReadFile(filepath.Clean(envPath))
	hosted, err := hostedSecret(string(existing))
	if err != nil {
		return err
	}

	// Merge rather than overwrite. In the customer Compose bundle this file is
	// the operator's own .env (ENCRYPTION_KEY, POSTGRES_*, VITE_*), mounted into
	// the init container; replacing it wiped those values on every init run.
	// An empty derived value (Zitadel does not return secrets for existing
	// objects) keeps the stored one.
	if err := updateComposeEnvLocked(envPath, [][2]string{
		// The hosted launchers register with it and the API accepts it (#933, D9, D14).
		{"STACKWEAVER_HOSTED_SECRET", hosted},
		{"ZITADEL_API_CLIENT_ID", apiClientID},
		{"ZITADEL_API_CLIENT_SECRET", apiClientSecret},
		{"ZITADEL_LOGIN_SERVICE_USER_TOKEN", loginServiceToken},
		{"ZITADEL_LOGIN_SERVICE_USER_ID", loginServiceUserID},
		{"ZITADEL_ISSUER", issuerURL},
		{"ZITADEL_EXTERNAL_HOST", externalHost},
		{"ZITADEL_TLS_MODE", tlsMode},
		{composeIDPSyncKey, idpSyncKey},
		{composeComplementTokenKey, complementTokenKey},
		{"ZITADEL_BFF_CLIENT_ID", bff.ClientID},
		{composeBFFSecretKey, bff.ClientSecret},
	}); err != nil {
		return err
	}
	fmt.Println(ComposeEnvWrittenMessage())
	return nil
}

// hostedSecret is the deployment's hosted registration secret (#933, D9, D14): the one an existing
// env file holds, else a newly generated one. It is a generated value, so it lives in the
// auto-generated .env and survives every later init run.
func hostedSecret(existing string) (string, error) {
	for _, line := range strings.Split(existing, "\n") {
		if v, ok := strings.CutPrefix(line, "STACKWEAVER_HOSTED_SECRET="); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generating the hosted registration secret: %w", err)
	}
	return "tfe-" + hex.EncodeToString(buf), nil
}

// mergeEnv sets each managed KEY=value in an env file's content: a key already
// present is replaced in place (first occurrence; later duplicates are dropped
// so the file stays unambiguous), a missing one is appended. Every other line,
// including comments and blank lines, is kept exactly as it was.
func mergeEnv(existing string, managed [][2]string) string {
	values := make(map[string]string, len(managed))
	for _, kv := range managed {
		values[kv[0]] = kv[1]
	}
	written := make(map[string]bool, len(managed))

	var out []string
	if existing != "" {
		for _, line := range strings.Split(strings.TrimSuffix(existing, "\n"), "\n") {
			key, _, isAssignment := strings.Cut(line, "=")
			key = strings.TrimSpace(key)
			value, isManaged := values[key]
			if !isAssignment || !isManaged || strings.HasPrefix(strings.TrimSpace(line), "#") {
				out = append(out, line)
				continue
			}
			if written[key] {
				continue
			}
			out = append(out, key+"="+value)
			written[key] = true
		}
	}
	for _, kv := range managed {
		if !written[kv[0]] {
			out = append(out, kv[0]+"="+kv[1])
		}
	}
	return strings.Join(out, "\n") + "\n"
}
