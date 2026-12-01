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
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestIsBlockedGitHubUserOAuthKey(t *testing.T) {
	blocked := []string{
		"GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		"SCION_USER_GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN",
		"SCION_GITHUB_APP_CLIENT_SECRET", "GITHUB_APP_CLIENT_SECRET", "GITHUB_CLIENT_SECRET",
		"github_oauth.refresh", "github_oauth.",
	}
	for _, k := range blocked {
		assert.True(t, isBlockedGitHubUserOAuthKey(k), "%q must be blocked for user agents", k)
	}
	for _, k := range []string{"OPENAI_API_KEY", "GITHUB_OAUTH", "my_github_oauth.x", ""} {
		assert.False(t, isBlockedGitHubUserOAuthKey(k), "%q must not be blocked", k)
	}
}

// Installation agents must keep the narrower list: copilot-wes supports a
// stored COPILOT_GITHUB_TOKEN as api-key auth for them.
func TestGitHubUserOAuthBlockList_DoesNotBroadenInstallation(t *testing.T) {
	assert.False(t, isBlockedInstallationGitHubEnvKey("COPILOT_GITHUB_TOKEN"))
	assert.False(t, isBlockedInstallationGitHubEnvKey("GITHUB_CLIENT_SECRET"))
	assert.True(t, isBlockedGitHubUserOAuthKey("COPILOT_GITHUB_TOKEN"))
}

func TestUsesUserOAuthGitHubToken(t *testing.T) {
	mk := func(pref string) *store.Agent {
		return &store.Agent{AppliedConfig: &store.AgentAppliedConfig{GitHubTokenPreference: pref}}
	}
	assert.True(t, usesUserOAuthGitHubToken(mk("user")))
	assert.False(t, usesUserOAuthGitHubToken(mk("installation")))
	assert.False(t, usesUserOAuthGitHubToken(mk("")))
	assert.False(t, usesUserOAuthGitHubToken(nil))
}
