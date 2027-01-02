// Copyright (c) 2025 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"context"
	"strings"
	"testing"

	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/admin"
	idppb "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/idp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// #829 AC25 (Q11): an Azure IdP without a tenant ID would use the "common" tenant, which lets
// any Microsoft account sign in and, with signup open to SSO (Q9), create a verified account.
func TestAzureTenant(t *testing.T) {
	tenant, err := azureTenant("11111111-2222-3333-4444-555555555555", false)
	if err != nil || tenant.GetTenantId() != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("a tenant ID must be used as-is: %v, %v", tenant, err)
	}

	_, err = azureTenant("", false)
	if err == nil || !strings.Contains(err.Error(), "AZURE_AD_TENANT_ID") || !strings.Contains(err.Error(), "AZURE_AD_ALLOW_MULTI_TENANT") {
		t.Fatalf("an empty tenant must be refused, naming both variables: %v", err)
	}

	tenant, err = azureTenant("", true)
	if err != nil || tenant.GetTenantType() != idppb.AzureADTenantType_AZURE_AD_TENANT_TYPE_COMMON {
		t.Fatalf("the explicit opt-in allows the common tenant: %v, %v", tenant, err)
	}
}

// #829 Q9/AC22: an IdP the operator configured may create accounts, which the auth proxy checks
// through Zitadel's creationAllowed filter.
func TestExternalIdPOptionsAllowCreation(t *testing.T) {
	opts := externalIdPOptions()
	if !opts.GetIsCreationAllowed() || !opts.GetIsAutoCreation() {
		t.Fatalf("configured IdPs must allow user creation: %+v", opts)
	}
}

type interruptedProviderSetup struct {
	admin.AdminServiceClient
	created     *idppb.Provider
	attached    string
	interrupted bool
}

func (f *interruptedProviderSetup) create(name string, kind idppb.ProviderType) (string, error) {
	if f.created != nil {
		return "", status.Error(codes.AlreadyExists, "retried creation of the existing provider")
	}
	f.created = &idppb.Provider{
		Id: "created-provider", Name: name, Type: kind, Owner: idppb.IDPOwnerType_IDP_OWNER_TYPE_SYSTEM,
		State: idppb.IDPState_IDP_STATE_ACTIVE,
	}
	return f.created.GetId(), nil
}

func (f *interruptedProviderSetup) ListLoginPolicyIDPs(context.Context, *admin.ListLoginPolicyIDPsRequest, ...grpc.CallOption) (*admin.ListLoginPolicyIDPsResponse, error) {
	return &admin.ListLoginPolicyIDPsResponse{}, nil
}

func (f *interruptedProviderSetup) ListProviders(_ context.Context, req *admin.ListProvidersRequest, _ ...grpc.CallOption) (*admin.ListProvidersResponse, error) {
	if f.created == nil {
		return &admin.ListProvidersResponse{}, nil
	}
	if len(req.GetQueries()) != 1 || req.GetQueries()[0].GetIdpNameQuery().GetName() != f.created.GetName() {
		return nil, status.Error(codes.InvalidArgument, "expected lookup by the configured name")
	}
	wrongType := &idppb.Provider{
		Id: "wrong-type", Name: f.created.GetName(), Type: idppb.ProviderType_PROVIDER_TYPE_JWT,
		Owner: idppb.IDPOwnerType_IDP_OWNER_TYPE_SYSTEM, State: idppb.IDPState_IDP_STATE_ACTIVE,
	}
	orgOwned := &idppb.Provider{
		Id: "org-provider", Name: f.created.GetName(), Type: f.created.GetType(),
		Owner: idppb.IDPOwnerType_IDP_OWNER_TYPE_ORG, State: idppb.IDPState_IDP_STATE_ACTIVE,
	}
	return &admin.ListProvidersResponse{Result: []*idppb.Provider{wrongType, orgOwned, f.created}}, nil
}

func (f *interruptedProviderSetup) AddGenericOIDCProvider(_ context.Context, req *admin.AddGenericOIDCProviderRequest, _ ...grpc.CallOption) (*admin.AddGenericOIDCProviderResponse, error) {
	id, err := f.create(req.GetName(), idppb.ProviderType_PROVIDER_TYPE_OIDC)
	return &admin.AddGenericOIDCProviderResponse{Id: id}, err
}

func (f *interruptedProviderSetup) AddAzureADProvider(_ context.Context, req *admin.AddAzureADProviderRequest, _ ...grpc.CallOption) (*admin.AddAzureADProviderResponse, error) {
	id, err := f.create(req.GetName(), idppb.ProviderType_PROVIDER_TYPE_AZURE_AD)
	return &admin.AddAzureADProviderResponse{Id: id}, err
}

func (f *interruptedProviderSetup) UpdateGenericOIDCProvider(_ context.Context, req *admin.UpdateGenericOIDCProviderRequest, _ ...grpc.CallOption) (*admin.UpdateGenericOIDCProviderResponse, error) {
	if req.GetId() != f.created.GetId() {
		return nil, status.Error(codes.InvalidArgument, "updated a different provider")
	}
	return &admin.UpdateGenericOIDCProviderResponse{}, nil
}

func (f *interruptedProviderSetup) UpdateAzureADProvider(_ context.Context, req *admin.UpdateAzureADProviderRequest, _ ...grpc.CallOption) (*admin.UpdateAzureADProviderResponse, error) {
	if req.GetId() != f.created.GetId() {
		return nil, status.Error(codes.InvalidArgument, "updated a different provider")
	}
	return &admin.UpdateAzureADProviderResponse{}, nil
}

func (f *interruptedProviderSetup) AddIDPToLoginPolicy(_ context.Context, req *admin.AddIDPToLoginPolicyRequest, _ ...grpc.CallOption) (*admin.AddIDPToLoginPolicyResponse, error) {
	if f.created == nil || req.GetIdpId() != f.created.GetId() {
		return nil, status.Error(codes.InvalidArgument, "attached a different provider")
	}
	if !f.interrupted {
		f.interrupted = true
		return nil, status.Error(codes.Unavailable, "interrupted before attachment")
	}
	f.attached = req.GetIdpId()
	return &admin.AddIDPToLoginPolicyResponse{}, nil
}

func TestConfigureProviderRecoversAfterCreationBeforeAttachment(t *testing.T) {
	for _, test := range []struct {
		name      string
		configure func(*Client) error
	}{
		{
			name: "Generic OIDC",
			configure: func(c *Client) error {
				return c.ConfigureGenericOIDCProvider("SSO", "https://idp.example.test", "client", "secret")
			},
		},
		{
			name: "Azure AD",
			configure: func(c *Client) error {
				return c.ConfigureAzureADProvider("client", "secret", "tenant", false)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &interruptedProviderSetup{}
			client := &Client{ctx: t.Context(), adminService: fake}
			if err := test.configure(client); status.Code(err) != codes.Unavailable || fake.created == nil || fake.attached != "" {
				t.Fatalf("want interruption after provider creation and before attachment, got %v", err)
			}
			id := fake.created.GetId()
			if err := test.configure(client); err != nil {
				t.Fatalf("resuming provider setup: %v", err)
			}
			if fake.attached != id {
				t.Errorf("attached provider = %q, want %q", fake.attached, id)
			}
		})
	}
}
