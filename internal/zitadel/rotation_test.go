// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package zitadel

import (
	"context"
	"fmt"
	"testing"

	filterpb "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/filter/v2"
	userV2 "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/user/v2"
	"google.golang.org/grpc"
)

type pagedPATService struct {
	userV2.UserServiceClient
}

func (pagedPATService) ListPersonalAccessTokens(_ context.Context, req *userV2.ListPersonalAccessTokensRequest, _ ...grpc.CallOption) (*userV2.ListPersonalAccessTokensResponse, error) {
	const count = 101
	page := req.GetPagination()
	offset, limit := page.GetOffset(), uint64(page.GetLimit())
	if limit == 0 || offset >= count {
		return nil, fmt.Errorf("unexpected pagination: offset %d, limit %d", offset, limit)
	}
	resp := &userV2.ListPersonalAccessTokensResponse{
		Pagination: &filterpb.PaginationResponse{TotalResult: count, AppliedLimit: uint64(page.GetLimit())},
	}
	for i := offset; i < min(count, offset+limit); i++ {
		resp.Result = append(resp.Result, &userV2.PersonalAccessToken{Id: fmt.Sprint(i)})
	}
	return resp, nil
}

func TestListReadsEveryPATPage(t *testing.T) {
	client := &Client{userService: pagedPATService{}}
	pats, err := client.List(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if len(pats) != 101 || pats[100].ID != "100" {
		t.Fatalf("read %d personal access tokens, want all 101", len(pats))
	}
}
