// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/admin"
	idppb "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/idp"
	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/object"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// isNotExisting returns true when err is a gRPC "NotFound" indicating
// the upstream record has been deleted while a stale projection still
// reports it. Used for the dead-ID fall-through: zitadel-init's
// findProviderByName can return an IdP ID that was removed from the
// underlying record table but is still attached to a login policy
// (the projection inconsistency observed 2026-05-12). When Update
// against that ID surfaces NotFound, the right move is to fall
// through to Create rather than fail or, worse, silently log
// "Updated" when nothing actually happened.
func isNotExisting(err error) bool {
	if err == nil {
		return false
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
		return true
	}
	es := strings.ToLower(err.Error())
	return strings.Contains(es, "notexisting") || strings.Contains(es, "doesn't exist") || strings.Contains(es, "does not exist")
}

// findInstanceProvidersByName prefers providers attached to the default login
// policy, returning them in projection order so callers can clean up duplicates.
// If no attachment exists, ListProviders can find a provider created by a run
// that stopped before attaching it. ListIDPs only lists legacy provider records.
func (c *Client) findInstanceProvidersByName(name string, kind idppb.ProviderType) ([]string, error) {
	resp, err := c.adminService.ListLoginPolicyIDPs(c.ctx, &admin.ListLoginPolicyIDPsRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing login policy IdPs: %w", err)
	}
	var ids []string
	for _, link := range resp.GetResult() {
		if link.GetIdpName() == name {
			ids = append(ids, link.GetIdpId())
		}
	}
	if len(ids) != 0 {
		return ids, nil
	}

	req := &admin.ListProvidersRequest{
		Query: &object.ListQuery{Limit: 100},
		Queries: []*admin.ProviderQuery{{Query: &admin.ProviderQuery_IdpNameQuery{
			IdpNameQuery: &idppb.IDPNameQuery{Name: name, Method: object.TextQueryMethod_TEXT_QUERY_METHOD_EQUALS},
		}}},
	}
	for {
		providers, err := c.adminService.ListProviders(c.ctx, req)
		if err != nil {
			return nil, fmt.Errorf("listing instance providers named %q: %w", name, err)
		}
		page := providers.GetResult()
		for _, provider := range page {
			if provider.GetName() == name && provider.GetType() == kind &&
				provider.GetOwner() == idppb.IDPOwnerType_IDP_OWNER_TYPE_SYSTEM {
				if len(ids) != 0 {
					return nil, fmt.Errorf("resuming setup of %q: multiple unattached providers match", name)
				}
				ids = append(ids, provider.GetId())
			}
		}
		req.Query.Offset += uint64(len(page))
		if total := providers.GetDetails().GetTotalResult(); req.Query.Offset >= total && (total != 0 || uint64(len(page)) < uint64(req.Query.Limit)) {
			return ids, nil
		}
		if len(page) == 0 {
			return nil, fmt.Errorf("listing instance providers named %q: Zitadel returned an incomplete list", name)
		}
	}
}

// sweepDuplicateIDPs detaches IDPs in `ids` from the default login
// policy and deletes the underlying IdP record. Used by the
// Configure*Provider functions to clean up duplicates created by prior
// runs (see findInstanceProvidersByName for why duplicates accumulated).
// Best-effort: logs and continues on per-ID failure rather than aborting
// the whole init, a stuck duplicate is less harmful than a failed init
// run that leaves the stack half-configured.
func (c *Client) sweepDuplicateIDPs(ids []string, providerName string) {
	for _, id := range ids {
		if _, err := c.adminService.RemoveIDPFromLoginPolicy(c.ctx, &admin.RemoveIDPFromLoginPolicyRequest{
			IdpId: id,
		}); err != nil && !isNotExisting(err) {
			fmt.Printf("⚠️  failed to detach duplicate %s '%s' from login policy: %v\n", providerName, id, err)
		}
		if _, err := c.adminService.RemoveIDP(c.ctx, &admin.RemoveIDPRequest{IdpId: id}); err != nil && !isNotExisting(err) {
			fmt.Printf("⚠️  failed to delete duplicate %s '%s': %v\n", providerName, id, err)
			continue
		}
		fmt.Printf("🧹 Removed duplicate %s IdP: %s\n", providerName, id)
	}
}

// addIDPToDefaultLoginPolicy attaches an instance-level IdP to the
// DEFAULT (instance-level) login policy so the button appears on the
// login screen for every org. Idempotent, "already exists" is treated
// as success. Wave 14: switched from `mgmtService.AddIDPToLoginPolicy`
// (which targeted the org-level custom login policy and required the
// caller's PAT to have org-scoped read access to the IdP) to
// `adminService.AddIDPToLoginPolicy` (instance-level default policy,
// matches the SYSTEM-scope of the auth proxy's PAT). See the
// AC-2/AC-39 Wave-14 root-cause note in the main plan for the full
// rationale.
func (c *Client) addIDPToDefaultLoginPolicy(idpID string) error {
	_, err := c.adminService.AddIDPToLoginPolicy(c.ctx, &admin.AddIDPToLoginPolicyRequest{
		IdpId: idpID,
	})
	if err != nil {
		errStr := strings.ToLower(err.Error())
		if strings.Contains(errStr, "already exists") || strings.Contains(errStr, "alreadyexists") {
			return nil
		}
		return fmt.Errorf("failed to add IdP to default login policy: %w", err)
	}
	return nil
}

// azureTenant picks the Azure AD tenant (#829 Q11). Without a tenant ID the "common" tenant
// would let any Microsoft account sign in and, because a configured IdP may create accounts
// (Q9), create a verified account, so it needs an explicit opt-in.
func azureTenant(tenantID string, allowMultiTenant bool) (*idppb.AzureADTenant, error) {
	switch {
	case tenantID != "":
		return &idppb.AzureADTenant{Type: &idppb.AzureADTenant_TenantId{TenantId: tenantID}}, nil
	case allowMultiTenant:
		return &idppb.AzureADTenant{Type: &idppb.AzureADTenant_TenantType{
			TenantType: idppb.AzureADTenantType_AZURE_AD_TENANT_TYPE_COMMON,
		}}, nil
	default:
		return nil, errors.New("AZURE_AD_TENANT_ID is empty: set it to your organisation's tenant, or set AZURE_AD_ALLOW_MULTI_TENANT=true to let any Microsoft account sign in and create an account")
	}
}

// externalIdPOptions are the options of every IdP zitadel-init configures. User creation is
// allowed: configuring the IdP is the operator's consent for its users to get accounts (#829
// Q9), and the auth proxy creates SSO accounts only for IdPs Zitadel reports as creation-allowed.
func externalIdPOptions() *idppb.Options {
	return &idppb.Options{
		IsCreationAllowed: true,                                              // the auth proxy's SSO-creation gate reads this
		IsAutoCreation:    true,                                              // JIT provisioning
		IsAutoUpdate:      true,                                              // Sync profile on subsequent logins
		IsLinkingAllowed:  true,                                              // Link to existing Zitadel users
		AutoLinking:       idppb.AutoLinkingOption_AUTO_LINKING_OPTION_EMAIL, // Match by email
	}
}

// ConfigureAzureADProvider configures Azure AD / Entra ID as an
// INSTANCE-level external identity provider. Instance scope so the
// auth-proxy's SYSTEM-scoped PAT can read the provider when serving
// the unauthenticated IdP picker (Wave 14 root cause for AC-2).
// Skipped if clientID is empty.
func (c *Client) ConfigureAzureADProvider(clientID, clientSecret, tenantID string, allowMultiTenant bool) error {
	if clientID == "" {
		return nil
	}

	const providerName = "Microsoft"

	tenant, err := azureTenant(tenantID, allowMultiTenant)
	if err != nil {
		return err
	}
	options := externalIdPOptions()
	scopes := []string{"openid", "profile", "email", "User.Read"}

	// Try Update first if a same-named provider is reported by the
	// projection. If the projection is stale and the record was actually
	// deleted (Wave 14 observed this on a previous-deploy upgrade), the
	// Update will surface NotFound, fall through to Create.
	//
	// If MULTIPLE same-named providers exist (a prior run with the broken
	// name-filter search created duplicates), keep the first, sweep the
	// rest, and Update the survivor.
	existingIDs, err := c.findInstanceProvidersByName(providerName, idppb.ProviderType_PROVIDER_TYPE_AZURE_AD)
	if err != nil {
		return fmt.Errorf("checking for an existing Azure AD provider: %w", err)
	}
	if len(existingIDs) > 1 {
		fmt.Printf("⚠️  Found %d duplicate Azure AD providers, sweeping %d\n", len(existingIDs), len(existingIDs)-1)
		c.sweepDuplicateIDPs(existingIDs[1:], providerName)
	}
	var existingID string
	if len(existingIDs) > 0 {
		existingID = existingIDs[0]
	}
	if existingID != "" {
		_, updErr := c.adminService.UpdateAzureADProvider(c.ctx, &admin.UpdateAzureADProviderRequest{
			Id:              existingID,
			Name:            providerName,
			ClientId:        clientID,
			ClientSecret:    clientSecret,
			Tenant:          tenant,
			EmailVerified:   true,
			Scopes:          scopes,
			ProviderOptions: options,
		})
		switch {
		case updErr == nil:
			fmt.Printf("✅ Updated Azure AD provider: %s\n", existingID)
			return c.addIDPToDefaultLoginPolicy(existingID)
		case isNotExisting(updErr):
			fmt.Printf("ℹ️  Stale projection entry %s for Azure AD, falling through to Create\n", existingID)
		default:
			return fmt.Errorf("failed to update Azure AD provider: %w", updErr)
		}
	}

	resp, err := c.adminService.AddAzureADProvider(c.ctx, &admin.AddAzureADProviderRequest{
		Name:            providerName,
		ClientId:        clientID,
		ClientSecret:    clientSecret,
		Tenant:          tenant,
		EmailVerified:   true, // Azure AD doesn't send email_verified claim; trust Azure emails
		Scopes:          scopes,
		ProviderOptions: options,
	})
	if err != nil {
		return fmt.Errorf("failed to add Azure AD provider: %w", err)
	}
	idpID := resp.GetId()
	fmt.Printf("✅ Created Azure AD provider (instance): %s\n", idpID)
	return c.addIDPToDefaultLoginPolicy(idpID)
}

// ConfigureGenericOIDCProvider configures a generic OIDC IdP (Okta,
// AWS Cognito, etc.) at INSTANCE level. Same Wave-14 rationale as
// ConfigureAzureADProvider, the picker fetch in the auth proxy uses
// a SYSTEM-scope PAT, so providers MUST live at instance level.
// Skipped if clientID is empty.
func (c *Client) ConfigureGenericOIDCProvider(name, issuer, clientID, clientSecret string) error {
	if clientID == "" {
		return nil
	}
	if name == "" {
		name = "SSO"
	}

	options := externalIdPOptions()
	scopes := []string{"openid", "profile", "email", "groups"}

	existingIDs, err := c.findInstanceProvidersByName(name, idppb.ProviderType_PROVIDER_TYPE_OIDC)
	if err != nil {
		return fmt.Errorf("checking for an existing OIDC provider: %w", err)
	}
	if len(existingIDs) > 1 {
		fmt.Printf("⚠️  Found %d duplicate OIDC providers named '%s', sweeping %d\n", len(existingIDs), name, len(existingIDs)-1)
		c.sweepDuplicateIDPs(existingIDs[1:], name)
	}
	var existingID string
	if len(existingIDs) > 0 {
		existingID = existingIDs[0]
	}
	if existingID != "" {
		_, updErr := c.adminService.UpdateGenericOIDCProvider(c.ctx, &admin.UpdateGenericOIDCProviderRequest{
			Id:               existingID,
			Name:             name,
			Issuer:           issuer,
			ClientId:         clientID,
			ClientSecret:     clientSecret,
			Scopes:           scopes,
			IsIdTokenMapping: false, // Use userinfo endpoint
			ProviderOptions:  options,
		})
		switch {
		case updErr == nil:
			fmt.Printf("✅ Updated Generic OIDC provider '%s': %s\n", name, existingID)
			return c.addIDPToDefaultLoginPolicy(existingID)
		case isNotExisting(updErr):
			fmt.Printf("ℹ️  Stale projection entry %s for OIDC provider '%s', falling through to Create\n", existingID, name)
		default:
			return fmt.Errorf("failed to update Generic OIDC provider '%s': %w", name, updErr)
		}
	}

	resp, err := c.adminService.AddGenericOIDCProvider(c.ctx, &admin.AddGenericOIDCProviderRequest{
		Name:             name,
		Issuer:           issuer,
		ClientId:         clientID,
		ClientSecret:     clientSecret,
		Scopes:           scopes,
		IsIdTokenMapping: false,
		ProviderOptions:  options,
	})
	if err != nil {
		return fmt.Errorf("failed to add Generic OIDC provider '%s': %w", name, err)
	}
	idpID := resp.GetId()
	fmt.Printf("✅ Created Generic OIDC provider '%s' (instance): %s\n", name, idpID)
	return c.addIDPToDefaultLoginPolicy(idpID)
}

// ConfigureIdentityProviders configures external identity providers based on environment variables.
// This is conditional: only configures providers whose env vars are set.
func (c *Client) ConfigureIdentityProviders() error {
	azureClientID := os.Getenv("AZURE_AD_CLIENT_ID")
	azureClientSecret := os.Getenv("AZURE_AD_CLIENT_SECRET")
	azureTenantID := os.Getenv("AZURE_AD_TENANT_ID")
	allowMultiTenant := false
	if raw := strings.TrimSpace(os.Getenv("AZURE_AD_ALLOW_MULTI_TENANT")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("parsing AZURE_AD_ALLOW_MULTI_TENANT %q: %w", raw, err)
		}
		allowMultiTenant = parsed
	}

	oidcName := os.Getenv("OIDC_IDP_NAME")
	oidcIssuer := os.Getenv("OIDC_IDP_ISSUER")
	oidcClientID := os.Getenv("OIDC_IDP_CLIENT_ID")
	oidcClientSecret := os.Getenv("OIDC_IDP_CLIENT_SECRET")

	hasAzure := azureClientID != ""
	hasOIDC := oidcClientID != ""

	if !hasAzure && !hasOIDC {
		fmt.Println("ℹ️  No external IdP environment variables set, skipping IdP configuration")
		return nil
	}

	fmt.Println()
	fmt.Println("--- Configuring External Identity Providers ---")

	if hasAzure {
		if err := c.ConfigureAzureADProvider(azureClientID, azureClientSecret, azureTenantID, allowMultiTenant); err != nil {
			return fmt.Errorf("failed to configure Azure AD provider: %w", err)
		}
	}

	if hasOIDC {
		if err := c.ConfigureGenericOIDCProvider(oidcName, oidcIssuer, oidcClientID, oidcClientSecret); err != nil {
			return fmt.Errorf("failed to configure Generic OIDC provider: %w", err)
		}
	}

	return nil
}
