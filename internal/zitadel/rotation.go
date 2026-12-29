// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"context"
	"fmt"
	"time"

	"github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/auth"
	filterpb "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/filter/v2"
	userV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/user/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/michielvha/stackweaver/scripts/zitadel-init/internal/rotation"
)

// Client implements rotation.Tokens over Zitadel's user service (#1205).
var _ rotation.Tokens = (*Client)(nil)

// List returns the user's personal access tokens.
func (c *Client) List(ctx context.Context, userID string) ([]rotation.PAT, error) {
	const pageSize = 100
	req := &userV2.ListPersonalAccessTokensRequest{
		Pagination: &filterpb.PaginationRequest{Limit: pageSize},
		Filters: []*userV2.PersonalAccessTokensSearchFilter{{
			Filter: &userV2.PersonalAccessTokensSearchFilter_UserIdFilter{UserIdFilter: &filterpb.IDFilter{Id: userID}},
		}},
	}
	var out []rotation.PAT
	for {
		resp, err := c.userService.ListPersonalAccessTokens(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("listing personal access tokens: %w", err)
		}
		page := resp.GetResult()
		for _, p := range page {
			out = append(out, rotation.PAT{
				ID:      p.GetId(),
				Created: p.GetCreationDate().AsTime(),
				Expires: p.GetExpirationDate().AsTime(),
			})
		}
		req.Pagination.Offset = uint64(len(out))
		total := resp.GetPagination().GetTotalResult()
		if req.Pagination.Offset >= total && (total > 0 || len(page) < pageSize) {
			return out, nil
		}
		if len(page) == 0 {
			return nil, fmt.Errorf("listing personal access tokens: Zitadel returned an incomplete list")
		}
	}
}

// Add creates a personal access token for the user, expiring at expires.
func (c *Client) Add(ctx context.Context, userID string, expires time.Time) (string, string, error) {
	resp, err := c.userService.AddPersonalAccessToken(ctx, &userV2.AddPersonalAccessTokenRequest{
		UserId:         userID,
		ExpirationDate: timestamppb.New(expires),
	})
	if err != nil {
		return "", "", fmt.Errorf("adding a personal access token: %w", err)
	}
	if resp.GetToken() == "" || resp.GetTokenId() == "" {
		return "", "", fmt.Errorf("adding a personal access token: Zitadel returned no token")
	}
	return resp.GetTokenId(), resp.GetToken(), nil
}

// Remove deletes one of the user's personal access tokens.
func (c *Client) Remove(ctx context.Context, userID, id string) error {
	if _, err := c.userService.RemovePersonalAccessToken(ctx, &userV2.RemovePersonalAccessTokenRequest{UserId: userID, TokenId: id}); err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("removing personal access token %s: %w", id, err)
	}
	return nil
}

// MyUserID returns the ID of the user the client's token belongs to: the IAM_OWNER machine user
// for the admin PAT.
func (c *Client) MyUserID(ctx context.Context) (string, error) {
	resp, err := c.api.AuthService().GetMyUser(ctx, &auth.GetMyUserRequest{})
	if err != nil {
		return "", fmt.Errorf("reading the token's own user: %w", err)
	}
	if id := resp.GetUser().GetId(); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("reading the token's own user: Zitadel returned no ID")
}

// LoginServiceUserID returns the ID of the login service user, empty when it does not exist.
func (c *Client) LoginServiceUserID(ctx context.Context) (string, error) {
	return c.findUserIDByLoginName(ctx, loginServiceUserName)
}
