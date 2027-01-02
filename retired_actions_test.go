// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	actionV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/action/v2"
	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/admin"
	appV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/application/v2"
	featureV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/feature/v2"
	filterV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/filter/v2"
	permissionV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/internal_permission/v2"
	orgV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/org/v2"
	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/policy"
	projectV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/project/v2"
	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/settings"
	userV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/user/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// The fake starts from an already provisioned Compose installation with a BFF app
// missing the logout URI and with two legacy targets attached beside an operator target.
type legacyZitadel struct {
	mu         sync.Mutex
	targets    []*actionV2.Target
	executions []*actionV2.Execution
	deleted    []string
	logout     string

	loginUserMissing bool
	loginCreates     int
	loginTokenCalls  int
}

func (f *legacyZitadel) request(ctx context.Context, req any, info *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if !slices.Equal(md.Get("authorization"), []string{"Bearer test-pat"}) &&
		!slices.Equal(md.Get("authorization"), []string{"bearer test-pat"}) {
		return nil, status.Error(codes.Unauthenticated, "expected the test PAT")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch req := req.(type) {
	case *orgV2.ListOrganizationsRequest:
		return &orgV2.ListOrganizationsResponse{Result: []*orgV2.Organization{{Id: "org"}}}, nil
	case *projectV2.ListProjectsRequest:
		return &projectV2.ListProjectsResponse{Projects: []*projectV2.Project{{ProjectId: "project"}}}, nil
	case *appV2.ListApplicationsRequest:
		for _, filter := range req.GetFilters() {
			switch filter.GetNameFilter().GetName() {
			case "IAC Platform API":
				return &appV2.ListApplicationsResponse{Applications: []*appV2.Application{{ApplicationId: "api"}}}, nil
			case "Stackweaver BFF":
				return &appV2.ListApplicationsResponse{Applications: []*appV2.Application{{ApplicationId: "bff"}}}, nil
			}
		}
		return &appV2.ListApplicationsResponse{}, nil
	case *appV2.GetApplicationRequest:
		if req.GetApplicationId() != "bff" {
			return nil, status.Error(codes.NotFound, "app")
		}
		return &appV2.GetApplicationResponse{Application: &appV2.Application{
			ApplicationId: "bff",
			ProjectId:     "project",
			Configuration: &appV2.Application_OidcConfiguration{OidcConfiguration: &appV2.OIDCConfiguration{
				ClientId: "bff-client", BackChannelLogoutUri: f.logout,
			}},
		}}, nil
	case *appV2.UpdateApplicationRequest:
		if req.GetApplicationId() != "bff" || req.GetProjectId() != "project" || req.GetOidcConfiguration() == nil {
			return nil, status.Error(codes.InvalidArgument, "expected the BFF app")
		}
		if uri := req.GetOidcConfiguration().BackChannelLogoutUri; uri != nil {
			f.logout = *uri
		}
		return &appV2.UpdateApplicationResponse{}, nil
	case *userV2.ListUsersRequest:
		if f.loginUserMissing {
			return &userV2.ListUsersResponse{}, nil
		}
		return &userV2.ListUsersResponse{Result: []*userV2.User{{UserId: "login"}}}, nil
	case *userV2.CreateUserRequest:
		if !f.loginUserMissing || req.GetUsername() != "login-ui-service" || req.GetMachine() == nil {
			return nil, status.Error(codes.InvalidArgument, "expected the missing login service user")
		}
		f.loginUserMissing = false
		f.loginCreates++
		return &userV2.CreateUserResponse{Id: "login"}, nil
	case *userV2.AddPersonalAccessTokenRequest:
		if f.loginUserMissing || req.GetUserId() != "login" {
			return nil, status.Error(codes.InvalidArgument, "expected the existing login service user")
		}
		f.loginTokenCalls++
		if f.loginTokenCalls == 1 {
			return nil, status.Error(codes.Unavailable, "interrupted before issuing the login PAT")
		}
		if f.loginTokenCalls > 2 {
			return nil, status.Error(codes.InvalidArgument, "login PAT is already stored")
		}
		return &userV2.AddPersonalAccessTokenResponse{TokenId: "login-token-id", Token: "login-token"}, nil //nolint:gosec // G101: fixture token
	case *permissionV2.ListAdministratorsRequest:
		return &permissionV2.ListAdministratorsResponse{Administrators: []*permissionV2.Administrator{{Roles: []string{"IAM_LOGIN_CLIENT"}}}}, nil
	case *featureV2.SetInstanceFeaturesRequest:
		return &featureV2.SetInstanceFeaturesResponse{}, nil
	case *admin.ListEmailProvidersRequest:
		return &admin.ListEmailProvidersResponse{}, nil
	case *admin.ListSMSProvidersRequest:
		return &admin.ListSMSProvidersResponse{}, nil
	case *admin.GetLoginPolicyRequest:
		return &admin.GetLoginPolicyResponse{Policy: &policy.LoginPolicy{HidePasswordReset: true}}, nil
	case *admin.ListOrgsRequest:
		return &admin.ListOrgsResponse{}, nil
	case *admin.GetOIDCSettingsRequest:
		return &admin.GetOIDCSettingsResponse{Settings: &settings.OIDCSettings{AccessTokenLifetime: durationpb.New(time.Hour)}}, nil
	case *admin.ListLoginPolicyIDPsRequest:
		return &admin.ListLoginPolicyIDPsResponse{}, nil
	case *admin.ListProvidersRequest:
		return &admin.ListProvidersResponse{}, nil
	case *admin.AddGenericOIDCProviderRequest:
		return &admin.AddGenericOIDCProviderResponse{Id: "oidc"}, nil
	case *admin.AddIDPToLoginPolicyRequest:
		return &admin.AddIDPToLoginPolicyResponse{}, nil
	case *actionV2.ListTargetsRequest:
		var targets []*actionV2.Target
		if len(req.GetFilters()) != 1 {
			return nil, status.Error(codes.InvalidArgument, "expected an exact target name")
		}
		filter := req.GetFilters()[0].GetTargetNameFilter()
		if filter.GetMethod() != filterV2.TextFilterMethod_TEXT_FILTER_METHOD_EQUALS {
			return nil, status.Error(codes.InvalidArgument, "expected an exact target name")
		}
		for _, target := range f.targets {
			if target.GetName() == filter.GetTargetName() {
				targets = append(targets, target)
			}
		}
		return &actionV2.ListTargetsResponse{Targets: targets, Pagination: &filterV2.PaginationResponse{TotalResult: uint64(len(targets))}}, nil
	case *actionV2.ListExecutionsRequest:
		var executions []*actionV2.Execution
		if len(req.GetFilters()) != 1 || req.GetFilters()[0].GetTargetFilter().GetTargetId() == "" {
			return nil, status.Error(codes.InvalidArgument, "expected a target ID")
		}
		for _, execution := range f.executions {
			if slices.Contains(execution.GetTargets(), req.GetFilters()[0].GetTargetFilter().GetTargetId()) {
				executions = append(executions, execution)
			}
		}
		// An operator binds the target after this snapshot, before the initializer can delete it.
		if req.GetFilters()[0].GetTargetFilter().GetTargetId() == "intent" {
			f.executions = append(f.executions, &actionV2.Execution{
				Condition: &actionV2.Condition{ConditionType: &actionV2.Condition_Function{
					Function: &actionV2.FunctionExecution{Name: "operator-added"},
				}},
				Targets: []string{"intent"},
			})
		}
		return &actionV2.ListExecutionsResponse{Executions: executions, Pagination: &filterV2.PaginationResponse{TotalResult: uint64(len(executions))}}, nil
	case *actionV2.DeleteTargetRequest:
		id := req.GetId()
		f.deleted = append(f.deleted, id)
		f.targets = slices.DeleteFunc(f.targets, func(target *actionV2.Target) bool { return target.GetId() == id })
		for _, execution := range f.executions {
			execution.Targets = slices.DeleteFunc(execution.Targets, func(target string) bool { return target == id })
		}
		return &actionV2.DeleteTargetResponse{}, nil
	default:
		return nil, status.Error(codes.Unimplemented, info.FullMethod)
	}
}

func TestInitializerPreservesLegacyActions(t *testing.T) {
	if os.Getenv("STACKWEAVER_TEST_INIT_CHILD") == "1" {
		main()
		return
	}
	const apiBase = "http://127.0.0.1:8022"
	const logout = apiBase + "/auth/oidc/end-session"
	for _, mode := range []string{"full", "api-urls"} {
		for _, provider := range []string{"", "oidc-client"} {
			name := mode + "/without provider"
			if provider != "" {
				name = mode + "/with provider"
			}
			t.Run(name, func(t *testing.T) {
				fake := &legacyZitadel{
					targets: []*actionV2.Target{
						{Id: "extra", Name: "operator"},
						{Id: "token", Name: "stackweaver-complement-token", Endpoint: apiBase + "/api/v2/zitadel/actions/complement-token", SigningKey: "token-key", Timeout: durationpb.New(10 * time.Second), TargetType: &actionV2.Target_RestCall{RestCall: &actionV2.RESTCall{}}},
						{Id: "intent", Name: "stackweaver-idp-sync", Endpoint: apiBase + "/api/v2/zitadel/actions/idp-sync", SigningKey: "intent-key", Timeout: durationpb.New(10 * time.Second), TargetType: &actionV2.Target_RestCall{RestCall: &actionV2.RESTCall{}}},
					},
					executions: []*actionV2.Execution{
						{Condition: &actionV2.Condition{ConditionType: &actionV2.Condition_Function{Function: &actionV2.FunctionExecution{Name: "preaccesstoken"}}}, Targets: []string{"token", "extra"}},
						{Condition: &actionV2.Condition{ConditionType: &actionV2.Condition_Response{Response: &actionV2.ResponseExecution{Condition: &actionV2.ResponseExecution_Method{Method: "/zitadel.user.v2.UserService/RetrieveIdentityProviderIntent"}}}}, Targets: []string{"extra", "intent"}},
					},
				}
				addr := serveInitializerZitadel(t, fake)

				dir := t.TempDir()
				envFile := filepath.Join(dir, ".env")
				env := []string{
					"STACKWEAVER_TEST_INIT_CHILD=1", "PROJECT_ROOT=" + dir, "ZITADEL_INIT_ENV_FILE=" + envFile,
					"ZITADEL_PAT=test-pat", "ZITADEL_INTERNAL_ADDR=" + addr,
					"ACTIONS_API_BASE_URL=" + apiBase, "ZITADEL_BFF_BACKCHANNEL_LOGOUT_URI=" + logout,
					"ZITADEL_RETIRED_IDP_SYNC_TARGET_ID=intent", "ZITADEL_RETIRED_COMPLEMENT_TOKEN_TARGET_ID=token",
					"OIDC_IDP_CLIENT_ID=" + provider, "OIDC_IDP_CLIENT_SECRET=oidc-secret", "OIDC_IDP_ISSUER=https://idp.example.test",
				}
				if mode == "api-urls" {
					env = append(env, "ZITADEL_INIT_MODE=api-urls", "ZITADEL_WEBHOOK_IDP_SYNC_KEY=intent-key", "ZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY=token-key")
				} else {
					const stored = "ZITADEL_BFF_CLIENT_SECRET=bff-secret\nZITADEL_LOGIN_SERVICE_USER_TOKEN=login-token\nZITADEL_WEBHOOK_IDP_SYNC_KEY=intent-key\nZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY=token-key\n"
					if err := os.WriteFile(envFile, []byte(stored), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInitializerPreservesLegacyActions$") //nolint:gosec // G204: os.Args[0] is this test binary
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("initializer: %v\n%s", err, out)
				}

				fake.mu.Lock()
				defer fake.mu.Unlock()
				if len(fake.deleted) != 0 || len(fake.targets) != 3 {
					t.Errorf("deleted targets = %v, want none\n%s", fake.deleted, out)
				}
				if !slices.Equal(fake.executions[0].GetTargets(), []string{"token", "extra"}) ||
					!slices.Equal(fake.executions[1].GetTargets(), []string{"extra", "intent"}) {
					t.Errorf("legacy execution bindings changed: %v", fake.executions)
				}
				for _, execution := range fake.executions[2:] {
					if !slices.Equal(execution.GetTargets(), []string{"intent"}) {
						t.Errorf("operator binding changed: %v", execution)
					}
				}
				if fake.logout != logout {
					t.Errorf("back-channel logout URI = %q, want %q\n%s", fake.logout, logout, out)
				}
			})
		}
	}
}

func serveInitializerZitadel(t *testing.T, fake *legacyZitadel) string {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(fake.request))
	t.Cleanup(server.Stop)
	actionV2.RegisterActionServiceServer(server, &actionV2.UnimplementedActionServiceServer{})
	admin.RegisterAdminServiceServer(server, &admin.UnimplementedAdminServiceServer{})
	appV2.RegisterApplicationServiceServer(server, &appV2.UnimplementedApplicationServiceServer{})
	featureV2.RegisterFeatureServiceServer(server, &featureV2.UnimplementedFeatureServiceServer{})
	orgV2.RegisterOrganizationServiceServer(server, &orgV2.UnimplementedOrganizationServiceServer{})
	permissionV2.RegisterInternalPermissionServiceServer(server, &permissionV2.UnimplementedInternalPermissionServiceServer{})
	projectV2.RegisterProjectServiceServer(server, &projectV2.UnimplementedProjectServiceServer{})
	userV2.RegisterUserServiceServer(server, &userV2.UnimplementedUserServiceServer{})
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().String()
}

func TestInitializerRecoversLoginTokenAfterInterruptedSetup(t *testing.T) {
	if os.Getenv("STACKWEAVER_TEST_INIT_CHILD") == "1" {
		main()
		return
	}

	fake := &legacyZitadel{loginUserMissing: true}
	addr := serveInitializerZitadel(t, fake)
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	if err := os.WriteFile(envFile, []byte("ZITADEL_BFF_CLIENT_SECRET=bff-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInitializerRecoversLoginTokenAfterInterruptedSetup$") //nolint:gosec // G204: os.Args[0] is this test binary
		cmd.Env = []string{
			"STACKWEAVER_TEST_INIT_CHILD=1", "PROJECT_ROOT=" + dir, "ZITADEL_INIT_ENV_FILE=" + envFile,
			"ZITADEL_PAT=test-pat", "ZITADEL_INTERNAL_ADDR=" + addr,
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := run(); err == nil || !strings.Contains(out, "interrupted before issuing the login PAT") {
		t.Fatalf("want interruption after user creation, got %v\n%s", err, out)
	}
	for _, attempt := range []string{"recovery", "unchanged rerun"} {
		t.Run(attempt, func(t *testing.T) {
			if out, err := run(); err != nil {
				t.Fatalf("initializer: %v\n%s", err, out)
			}
			assertEnv(t, envFile, map[string]string{
				"ZITADEL_LOGIN_SERVICE_USER_ID":    "login",
				"ZITADEL_LOGIN_SERVICE_USER_TOKEN": "login-token",
			})
		})
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.loginCreates != 1 || fake.loginTokenCalls != 2 {
		t.Errorf("got %d user creations and %d token requests, want one creation and two requests", fake.loginCreates, fake.loginTokenCalls)
	}
}
