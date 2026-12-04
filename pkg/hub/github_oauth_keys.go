// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hub

import (
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DispatchAgentGitHubTokenUser selects per-user GitHub App OAuth (ghu_) token
// delivery through the Hub broker. ghs_ installation tokens are never
// delivered to such agents.
const DispatchAgentGitHubTokenUser = "user"

// githubOAuthReservedKeyPrefix is a reserved namespace that no user, project
// or agent secret/env may occupy (like webhook_endpoint.).
const githubOAuthReservedKeyPrefix = "github_oauth." //nolint:unused // staged for Task 5 delivery/secret block list

// isBlockedGitHubUserOAuthKey reports whether key must never be delivered
// from user/project/config storage, nor read back by an agent, when the
// agent's GitHubTokenPreference is "user". It is a superset of
// isBlockedInstallationGitHubEnvKey. It applies to "user" agents only:
// installation agents keep isBlockedInstallationGitHubEnvKey unchanged so a
// stored COPILOT_GITHUB_TOKEN keeps working for them.
func isBlockedGitHubUserOAuthKey(key string) bool { //nolint:unused // staged for Task 5 delivery/secret block list
	if isBlockedInstallationGitHubEnvKey(key) {
		return true
	}
	switch key {
	case "COPILOT_GITHUB_TOKEN",
		"SCION_GITHUB_APP_CLIENT_SECRET",
		"GITHUB_APP_CLIENT_SECRET",
		"GITHUB_CLIENT_SECRET":
		return true
	}
	return strings.HasPrefix(key, githubOAuthReservedKeyPrefix)
}

// usesUserOAuthGitHubToken reports whether agent receives per-user OAuth
// (ghu_) GitHub tokens from the Hub broker.
func usesUserOAuthGitHubToken(agent *store.Agent) bool {
	return agentGitHubTokenPreference(agent) == DispatchAgentGitHubTokenUser
}
