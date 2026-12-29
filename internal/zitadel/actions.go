// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"fmt"
	"os"
	"time"

	actionV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/action/v2"
	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/management"
	"google.golang.org/protobuf/types/known/durationpb"
)

// findTargetByName searches for an existing Actions V2 target by name.
// Returns the target ID if found, empty string if not found.
func (c *Client) findTargetByName(name string) (*actionV2.Target, error) {
	resp, err := c.actionService.ListTargets(c.ctx, &actionV2.ListTargetsRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing targets: %w", err)
	}
	for _, t := range resp.GetTargets() {
		if t.GetName() == name {
			return t, nil
		}
	}
	return nil, nil
}

// webhookTarget is a target of ours in Zitadel.
type webhookTarget struct {
	id string
	// signingKey is empty when the target existed and the caller has its key.
	signingKey string
	// recovered reports that signingKey is that of a target that already existed.
	recovered bool
}

// getOrCreateTarget creates an Actions V2 target or updates it if it already exists.
// repair moves an existing target to endpoint when they differ. Callers set it only when the
// endpoint was configured explicitly: a target someone corrected in Zitadel must not be moved back
// to the localhost fallback.
// keyMissing says that the caller holds no signing key of an existing target and will store the one
// returned. That is the key Zitadel signs with now. Only when Zitadel has none to return does the
// target get a new one, which is in force at once: a receiver with an older key then refuses its
// calls.
func (c *Client) getOrCreateTarget(name, endpoint string, repair, keyMissing bool) (webhookTarget, error) {
	existing, err := c.findTargetByName(name)
	if err != nil {
		return webhookTarget{}, err
	}

	timeout := durationpb.New(10 * time.Second)

	if existing != nil {
		target := webhookTarget{id: existing.GetId()}
		if keyMissing {
			target.signingKey, target.recovered = existing.GetSigningKey(), true
		}
		renew := keyMissing && target.signingKey == ""

		// A wrong endpoint is repaired, because an install whose targets were registered at an
		// address Zitadel cannot reach never receives a call. Setting only the endpoint keeps the
		// key, which a running API may hold.
		update := &actionV2.UpdateTargetRequest{Id: target.id}
		move := repair && existing.GetEndpoint() != endpoint
		if move {
			update.Endpoint = &endpoint
		}
		if renew {
			update.ExpirationSigningKey = durationpb.New(0) // the only expiry Zitadel accepts for the old key
		}
		if move || renew {
			resp, err := c.actionService.UpdateTarget(c.ctx, update)
			if err != nil {
				return webhookTarget{}, fmt.Errorf("updating target %q: %w", name, err)
			}
			if renew {
				target.signingKey = resp.GetSigningKey()
			}
		}
		if keyMissing && target.signingKey == "" {
			return webhookTarget{}, fmt.Errorf("renewing the signing key of target %q: Zitadel returned no key", name)
		}

		if move {
			fmt.Printf("✅ Moved target '%s' to %s\n", name, endpoint)
		} else {
			fmt.Printf("✅ Using existing target '%s': %s\n", name, target.id)
		}
		switch {
		case renew:
			fmt.Printf("⚠️  Made a new signing key for target '%s': none was stored and Zitadel returned none. An API that is already running refuses this webhook until it has the new key\n", name)
		case keyMissing:
			fmt.Printf("✅ Read the signing key of target '%s' back from Zitadel, because none was stored. It did not change\n", name)
		}
		return target, nil
	}

	// Create new target
	resp, err := c.actionService.CreateTarget(c.ctx, &actionV2.CreateTargetRequest{
		Name: name,
		TargetType: &actionV2.CreateTargetRequest_RestCall{
			RestCall: &actionV2.RESTCall{
				InterruptOnError: false,
			},
		},
		Timeout:  timeout,
		Endpoint: endpoint,
	})
	if err != nil {
		return webhookTarget{}, fmt.Errorf("failed to create target '%s': %w", name, err)
	}

	fmt.Printf("✅ Created target '%s': %s\n", name, resp.GetId())
	return webhookTarget{id: resp.GetId(), signingKey: resp.GetSigningKey()}, nil
}

// setExecution creates or updates an Actions V2 execution that binds a target to a condition.
func (c *Client) setExecution(condition *actionV2.Condition, targetID string) error {
	_, err := c.actionService.SetExecution(c.ctx, &actionV2.SetExecutionRequest{
		Condition: condition,
		Targets:   []string{targetID},
	})
	if err != nil {
		return fmt.Errorf("failed to set execution: %w", err)
	}
	return nil
}

// cleanupActionsV1 removes any legacy Actions V1 actions and triggers.
// This is needed when migrating from V1 to V2, the old triggers won't fire
// with Login V2, so they should be cleaned up.
func (c *Client) cleanupActionsV1() {
	// Clear V1 triggers first (empty action lists)
	// FlowType "1" = External Authentication, TriggerType "1" = Post Authentication
	_, _ = c.mgmtService.SetTriggerActions(c.ctx, &management.SetTriggerActionsRequest{
		FlowType:    "1",
		TriggerType: "1",
		ActionIds:   []string{},
	})
	// FlowType "2" = Complement Token, TriggerType "5" = Pre Access Token Creation
	_, _ = c.mgmtService.SetTriggerActions(c.ctx, &management.SetTriggerActionsRequest{
		FlowType:    "2",
		TriggerType: "5",
		ActionIds:   []string{},
	})

	// Delete V1 actions if they exist
	for _, name := range []string{"captureGroups", "complementTokenGroups", "sw-capture-sso-groups", "sw-complement-token-groups"} {
		id, _ := c.findActionByName(name)
		if id != "" {
			_, _ = c.mgmtService.DeleteAction(c.ctx, &management.DeleteActionRequest{Id: id})
			fmt.Printf("🗑️  Removed legacy Actions V1 action '%s': %s\n", name, id)
		}
	}
}

// findActionByName searches for an existing V1 action by name (used for cleanup).
func (c *Client) findActionByName(name string) (string, error) {
	resp, err := c.mgmtService.ListActions(c.ctx, &management.ListActionsRequest{})
	if err != nil {
		return "", fmt.Errorf("failed to list actions: %w", err)
	}
	for _, a := range resp.GetResult() {
		if a.GetName() == name {
			return a.GetId(), nil
		}
	}
	return "", nil
}

// Action target names. The API recognises each webhook by its endpoint path, not by name.
const (
	idpSyncTargetName         = "stackweaver-idp-sync"
	complementTokenTargetName = "stackweaver-complement-token"
	idpSyncPath               = "/api/v2/zitadel/actions/idp-sync"
	complementTokenPath       = "/api/v2/zitadel/actions/complement-token" //nolint:gosec // G101: an API path, not a credential
)

// ActionsOptions says where ConfigureActions points the webhook targets.
type ActionsOptions struct {
	// BaseURL is the API as Zitadel reaches it (ACTIONS_API_BASE_URL). Empty falls back to
	// http://localhost:8022, which suits only a Zitadel on the API's host network and is never
	// used to move an existing target.
	BaseURL string
	// PendingBase, when set, means the API's host cannot be saved yet: Zitadel resolves a URL's
	// host when it stores it, and on a fresh Compose install the api container starts only after
	// zitadel-init. New targets are then created under this address (on Zitadel itself), so their
	// signing keys still reach .env before the API starts, and existing targets are left alone.
	// The api-urls run moves them to BaseURL once the API is up.
	PendingBase string
	// RequireExisting is the api-urls run: it moves existing targets to BaseURL and never creates
	// one, because a created target's signing key would not reach the API already running.
	RequireExisting bool
	// IDPSyncKeyMissing and ComplementTokenKeyMissing ask for the signing key of an existing target.
	// Set one only when no key is stored for that target and this run stores the one returned.
	IDPSyncKeyMissing, ComplementTokenKeyMissing bool
	// APIAdvice tells the operator how a running API gets a recovered key. It is printed as soon as
	// there is one, because a later step may still end the run.
	APIAdvice string
}

// WebhookKeys are the signing keys the API verifies the webhooks with. One that is empty is
// already stored.
type WebhookKeys struct {
	IDPSync, ComplementToken string
	// Recovered reports that a key was missing for a target that already existed, so an API may be
	// running without it or with an older one.
	Recovered bool
}

// ConfigureActions sets up Zitadel Actions V2 for SSO group claim passthrough.
//
// Actions V2 uses external HTTP webhooks instead of embedded JavaScript.
// This is the officially supported mechanism for Login V2, which uses the Session API
// and does NOT trigger Actions V1 flows. See: https://github.com/zitadel/zitadel/issues/11095
//
// Two webhooks are configured:
//
// 1. IDP Sync (Response on RetrieveIdentityProviderIntent):
//
//	When a user authenticates via an external IdP, Zitadel sends the IdP's raw claims
//	(including group memberships) to our webhook. The webhook extracts the groups
//	and stores them as user metadata in Zitadel. This is provider-agnostic and works
//	with any OIDC provider (Azure AD, Okta, Cognito, Google, etc.).
//
// 2. Complement Token (Function preaccesstoken):
//
//	Before every access token is created, Zitadel sends the user's metadata to our webhook.
//	The webhook reads the sso_groups metadata and includes it as a custom claim in the JWT,
//	which StackWeaver then uses for automatic team assignment.
//
// Returns the signing keys of the targets it created and those opts names as missing, so they can be
// passed to the API server.
func (c *Client) ConfigureActions(opts ActionsOptions) (WebhookKeys, error) {
	azureClientID := os.Getenv("AZURE_AD_CLIENT_ID")
	oidcClientID := os.Getenv("OIDC_IDP_CLIENT_ID")

	if azureClientID == "" && oidcClientID == "" {
		// No external IdPs configured, skip actions
		return WebhookKeys{}, nil
	}

	fmt.Println()
	fmt.Println("--- Configuring Zitadel Actions V2 for SSO Group Claims ---")

	// The API server webhook endpoint, as Zitadel reaches it: the Compose files set
	// ACTIONS_API_BASE_URL to the api service on the bridge network, and the Helm chart to the
	// in-cluster service URL. localhost suits only a Zitadel running on the API's host network.
	apiBaseURL := opts.BaseURL
	configured := apiBaseURL != ""
	if !configured {
		apiBaseURL = "http://localhost:8022"
	}
	base, repair := apiBaseURL, configured
	if opts.PendingBase != "" {
		base, repair = opts.PendingBase, false
		fmt.Printf("ℹ️  The API is not reachable yet; new targets wait at %s until the api-urls run moves them\n", opts.PendingBase)
	}

	if opts.RequireExisting {
		for _, name := range []string{idpSyncTargetName, complementTokenTargetName} {
			existing, err := c.findTargetByName(name)
			if err != nil {
				return WebhookKeys{}, err
			}
			if existing == nil {
				return WebhookKeys{}, fmt.Errorf("target %q does not exist; zitadel-init creates it, so run zitadel-init first", name)
			}
		}
	} else {
		// Clean up any legacy Actions V1 configuration
		c.cleanupActionsV1()
	}

	// Target 1: IDP Sync webhook
	// Receives the RetrieveIdentityProviderIntent response with IdP claims.
	// Extracts groups and stores them as user metadata.
	idpSync, err := c.getOrCreateTarget(idpSyncTargetName, base+idpSyncPath, repair, opts.IDPSyncKeyMissing)
	if err != nil {
		return WebhookKeys{}, fmt.Errorf("failed to create IDP sync target: %w", err)
	}
	if idpSync.recovered {
		fmt.Printf("ℹ️  %s\n", opts.APIAdvice)
	}

	// Target 2: Complement Token webhook
	// Reads user metadata and appends sso_groups claim to access tokens.
	complementToken, err := c.getOrCreateTarget(complementTokenTargetName, base+complementTokenPath, repair, opts.ComplementTokenKeyMissing)
	if err != nil {
		return WebhookKeys{}, fmt.Errorf("failed to create complement token target: %w", err)
	}
	if complementToken.recovered {
		fmt.Printf("ℹ️  %s\n", opts.APIAdvice)
	}

	// Execution 1: Trigger IDP Sync after external authentication
	// Condition: Response on /zitadel.user.v2.UserService/RetrieveIdentityProviderIntent
	err = c.setExecution(
		&actionV2.Condition{
			ConditionType: &actionV2.Condition_Response{
				Response: &actionV2.ResponseExecution{
					Condition: &actionV2.ResponseExecution_Method{
						Method: "/zitadel.user.v2.UserService/RetrieveIdentityProviderIntent",
					},
				},
			},
		},
		idpSync.id,
	)
	if err != nil {
		return WebhookKeys{}, fmt.Errorf("failed to set IDP sync execution: %w", err)
	}
	fmt.Println("✅ Set execution: Response on RetrieveIdentityProviderIntent → IDP Sync webhook")

	// Execution 2: Add sso_groups claim to access tokens
	// Condition: Function preaccesstoken
	err = c.setExecution(
		&actionV2.Condition{
			ConditionType: &actionV2.Condition_Function{
				Function: &actionV2.FunctionExecution{
					Name: "preaccesstoken",
				},
			},
		},
		complementToken.id,
	)
	if err != nil {
		return WebhookKeys{}, fmt.Errorf("failed to set complement token execution: %w", err)
	}
	fmt.Println("✅ Set execution: Function preaccesstoken → Complement Token webhook")

	return WebhookKeys{
		IDPSync:         idpSync.signingKey,
		ComplementToken: complementToken.signingKey,
		Recovered:       idpSync.recovered || complementToken.recovered,
	}, nil
}
