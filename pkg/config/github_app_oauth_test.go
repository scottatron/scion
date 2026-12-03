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

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGitHubAppOAuthConfig_V1RoundTrip(t *testing.T) {
	v1 := &V1ServerConfig{
		GitHubApp: &V1GitHubAppConfig{
			AppID:                 42,
			OAuthClientID:         "Iv1.abc",
			OAuthClientSecretPath: "/run/github-app-oauth/client-secret",
			OAuthRedirectURL:      "https://hub.example.com/api/v1/github-oauth/callback",
			OAuthAPIBaseURL:       "https://api.github.com",
		},
	}
	gc := ConvertV1ServerToGlobalConfig(v1)
	assert.Equal(t, "Iv1.abc", gc.GitHubApp.OAuthClientID)
	assert.Equal(t, "/run/github-app-oauth/client-secret", gc.GitHubApp.OAuthClientSecretPath)
	assert.Equal(t, "https://hub.example.com/api/v1/github-oauth/callback", gc.GitHubApp.OAuthRedirectURL)
	assert.Equal(t, "https://api.github.com", gc.GitHubApp.OAuthAPIBaseURL)

	back := ConvertGlobalToV1ServerConfig(gc)
	assert.Equal(t, v1.GitHubApp, back.GitHubApp)
}

func TestGitHubAppOAuthConfig_V1RoundTrip_OAuthOnly(t *testing.T) {
	v1 := &V1ServerConfig{
		GitHubApp: &V1GitHubAppConfig{
			OAuthClientID:         "Iv1.abc",
			OAuthClientSecretPath: "/run/github-app-oauth/client-secret",
			OAuthRedirectURL:      "https://hub.example.com/api/v1/github-oauth/callback",
			OAuthAPIBaseURL:       "https://api.github.com",
		},
	}
	gc := ConvertV1ServerToGlobalConfig(v1)
	back := ConvertGlobalToV1ServerConfig(gc)
	if assert.NotNil(t, back.GitHubApp) {
		assert.Equal(t, "Iv1.abc", back.GitHubApp.OAuthClientID)
		assert.Equal(t, "/run/github-app-oauth/client-secret", back.GitHubApp.OAuthClientSecretPath)
		assert.Equal(t, "https://hub.example.com/api/v1/github-oauth/callback", back.GitHubApp.OAuthRedirectURL)
		assert.Equal(t, "https://api.github.com", back.GitHubApp.OAuthAPIBaseURL)
	}

	empty := ConvertGlobalToV1ServerConfig(ConvertV1ServerToGlobalConfig(&V1ServerConfig{
		GitHubApp: &V1GitHubAppConfig{},
	}))
	assert.Nil(t, empty.GitHubApp)
}
