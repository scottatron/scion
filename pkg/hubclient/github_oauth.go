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

package hubclient

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

const (
	githubOAuthStatusPath = "/api/v1/github-oauth/status"
	githubOAuthPath       = "/api/v1/github-oauth"
)

// GitHubOAuthService reads and removes the calling user's GitHub OAuth
// connection (docs/specs/github-oauth-broker-contract.md §6). Connecting
// requires a browser: open GitHubOAuthAuthorizePath on the Hub.
type GitHubOAuthService interface {
	// Status returns the connection status (GET /api/v1/github-oauth/status).
	// Never returns token material.
	Status(ctx context.Context) (*GitHubOAuthStatus, error)

	// Disconnect revokes and removes the connection (DELETE /api/v1/github-oauth).
	Disconnect(ctx context.Context) error
}

// GitHubOAuthAuthorizePath is the Hub path a browser opens to start connecting.
const GitHubOAuthAuthorizePath = "/api/v1/github-oauth/authorize"

type githubOAuthService struct {
	c *client
}

// GitHubOAuthStatus is the GET /api/v1/github-oauth/status response.
type GitHubOAuthStatus struct {
	Configured            bool       `json:"configured"`
	ExperimentDisabled    bool       `json:"experiment_disabled,omitempty"`
	Status                string     `json:"status"`
	Connected             bool       `json:"connected"`
	GitHubLogin           string     `json:"github_login,omitempty"`
	GitHubUserID          int64      `json:"github_user_id,omitempty"`
	DisplayName           string     `json:"display_name,omitempty"`
	NoreplyEmail          string     `json:"noreply_email,omitempty"`
	Generation            int64      `json:"generation"`
	AccessTokenExpiresAt  *time.Time `json:"access_token_expires_at,omitempty"`
	RefreshTokenExpiresAt *time.Time `json:"refresh_token_expires_at,omitempty"`
	ConnectedAt           *time.Time `json:"connected_at,omitempty"`
	LastRefreshedAt       *time.Time `json:"last_refreshed_at,omitempty"`
	StatusReason          string     `json:"status_reason,omitempty"`
}

func (s *githubOAuthService) Status(ctx context.Context) (*GitHubOAuthStatus, error) {
	resp, err := s.c.get(ctx, githubOAuthStatusPath, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[GitHubOAuthStatus](resp)
}

func (s *githubOAuthService) Disconnect(ctx context.Context) error {
	resp, err := s.c.deleteNoRetry(ctx, githubOAuthPath, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}
