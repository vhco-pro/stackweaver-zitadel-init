// Copyright (c) 2026 VH & Co BV. Licensed under the Business Source License 1.1. See LICENSE for details.

package export

// GeneratedNames are the values zitadel-init generates into .env, all of which the API reads. A
// test in the monorepo keeps the list equal to envfile.Generated.
var GeneratedNames = []string{
	"STACKWEAVER_HOSTED_SECRET",
	"ZITADEL_API_CLIENT_ID",
	"ZITADEL_API_CLIENT_SECRET",
	"ZITADEL_LOGIN_SERVICE_USER_TOKEN",
	"ZITADEL_LOGIN_SERVICE_USER_ID",
	"ZITADEL_WEBHOOK_IDP_SYNC_KEY",
	"ZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY",
	"ZITADEL_BFF_CLIENT_ID",
	"ZITADEL_BFF_CLIENT_SECRET",
}

// LauncherNames are the values the launcher reads.
var LauncherNames = []string{"STACKWEAVER_HOSTED_SECRET"}

// SingleSignOnNames are the values zitadel-init generates only when an external identity provider
// is configured. Without one they are empty, and the API refuses the webhooks they sign.
var SingleSignOnNames = []string{
	"ZITADEL_WEBHOOK_IDP_SYNC_KEY",
	"ZITADEL_WEBHOOK_COMPLEMENT_TOKEN_KEY",
}

// APIUser is the user and group the API and orchestrator images run as. A test in the monorepo
// keeps it equal to the user backend/Dockerfile creates.
const APIUser = 1001
