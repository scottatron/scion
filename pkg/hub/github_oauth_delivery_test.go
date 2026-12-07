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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func newUserModeAgent(t *testing.T, e *ghOAuthEnv, ancestry []string) *store.Agent {
	t.Helper()
	ctx := context.Background()
	p := &store.Project{ID: api.NewUUID(), Name: "um-proj", Slug: "um-proj-" + api.NewUUID()[:8]}
	if len(ancestry) > 1 {
		// A delegation chain lives in one project.
		parent, err := e.st.GetAgent(ctx, ancestry[len(ancestry)-1])
		require.NoError(t, err)
		p.ID = parent.ProjectID
	} else {
		require.NoError(t, e.st.CreateProject(ctx, p))
		grantProjectAccessOnly(t, e.st, e.user.ID, p.ID)
	}
	a := &store.Agent{
		ID: api.NewUUID(), Slug: "um-agent-" + api.NewUUID()[:8], Name: "um-agent", ProjectID: p.ID,
		CreatedBy: e.user.ID, Ancestry: ancestry,
		AppliedConfig: &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenUser, AgentRole: string(AgentRoleBaseline), GitHubUserTokenAPIBase: e.srv.normalizedAppAPIBase()},
	}
	require.NoError(t, e.st.CreateAgent(ctx, a))
	delegatorType, delegatorID := store.DelegationPrincipalUser, e.user.ID
	if len(ancestry) > 1 {
		delegatorType, delegatorID = store.DelegationPrincipalAgent, ancestry[len(ancestry)-1]
	}
	recordImageTestDelegationEdge(t, e.st, delegatorType, delegatorID, store.DelegationPrincipalAgent, a.ID, p.ID)
	return a
}

func userModeRefresh(t *testing.T, e *ghOAuthEnv, a *store.Agent, ancestry []string) (int, string) {
	t.Helper()
	tok := e.srv.generateRecordedAgentToken(t, a.ID, a.ProjectID, []AgentTokenScope{ScopeAgentTokenRefresh}, ancestry)
	rec := doRequestWithAgentToken(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/refresh-token", nil, tok)
	return rec.Code, rec.Body.String()
}

func TestUserModeRefresh_ReturnsBrokerTokenNeverRefreshToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	a := newUserModeAgent(t, e, []string{e.user.ID})

	code, body := userModeRefresh(t, e, a, []string{e.user.ID})
	require.Equal(t, http.StatusOK, code, body)
	var resp struct {
		Token       string          `json:"token"`
		TokenType   string          `json:"token_type"`
		Generation  int64           `json:"generation"`
		ExpiresAt   string          `json:"expires_at"`
		GitIdentity json.RawMessage `json:"git_identity"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	assert.Equal(t, "ghu_1", resp.Token)
	assert.Equal(t, "user", resp.TokenType)
	assert.NotEmpty(t, resp.ExpiresAt)
	assert.NotEmpty(t, resp.GitIdentity)
	assert.NotContains(t, body, "ghr_")
}

func TestUserModeRefresh_OAuthHostBoundToLaunch(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	a := newUserModeAgent(t, e, []string{e.user.ID})
	a.AppliedConfig.GitHubUserTokenAPIBase = ""
	require.NoError(t, e.st.UpdateAgent(context.Background(), a))
	chain := []string{e.user.ID}

	code, body := userModeRefresh(t, e, a, chain)
	assert.Equal(t, http.StatusConflict, code, "unbound agent fails closed")
	assert.Contains(t, body, "github_oauth_host_mismatch")
	assert.NotContains(t, body, "ghu_")

	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
	cls := map[string]api.EnvKind{}
	_, _, err := d.deliverUserGitHubToken(context.Background(), a, map[string]string{}, &cls, nil, nil, "test")
	require.NoError(t, err)
	stored, err := e.st.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, e.srv.normalizedAppAPIBase(), stored.AppliedConfig.GitHubUserTokenAPIBase)

	code, body = userModeRefresh(t, e, stored, chain)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "ghu_")

	e.srv.config.GitHubAppConfig.OAuthAPIBaseURL = "https://ghes.example.com/api/v3"
	e.srv.config.GitHubAppConfig.APIBaseURL = "https://ghes.example.com/api/v3"
	code, body = userModeRefresh(t, e, stored, chain)
	assert.Equal(t, http.StatusUnauthorized, code, "a grant from the old instance is a cutoff")
	assert.Contains(t, body, "github_reauth_required")
	assert.NotContains(t, body, "ghu_")

	e.srv.config.GitHubAppConfig.OAuthAPIBaseURL = "https://api.github.test"
	e.srv.config.GitHubAppConfig.APIBaseURL = "https://api.github.test"
	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	code, body = userModeRefresh(t, e, stored, chain)
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Contains(t, body, "github_auth_disconnected")
}

func TestUserModeRefresh_DisconnectedAndForeignOrigin(t *testing.T) {
	e := newGHOAuthEnv(t)
	a := newUserModeAgent(t, e, []string{e.user.ID})

	code, body := userModeRefresh(t, e, a, []string{e.user.ID})
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Contains(t, body, "github_auth_disconnected")

	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	code, _ = userModeRefresh(t, e, a, []string{"someone-else"})
	assert.Equal(t, http.StatusForbidden, code)
}

func TestUserModeHeartbeat_ReportsGenerationOnlyForUserAgents(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	a := newUserModeAgent(t, e, []string{e.user.ID})
	tok := e.srv.generateRecordedAgentToken(t, a.ID, a.ProjectID, []AgentTokenScope{ScopeAgentStatusUpdate}, []string{e.user.ID})

	rec := doRequestWithAgentToken(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/status", map[string]any{"heartbeat": true}, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out statusUpdateResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.NotNil(t, out.GitHubTokenGeneration)
	assert.Equal(t, e.row().Generation, *out.GitHubTokenGeneration)
}

func TestUserModeDispatch_InjectsBrokerTokenStripsDoorsFailsClosed(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	a := newUserModeAgent(t, e, []string{e.user.ID})
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}

	env := map[string]string{"GITHUB_TOKEN": "ghp_pat", "GH_TOKEN": "x", "COPILOT_GITHUB_TOKEN": "y", "KEEP": "1"}
	cls := map[string]api.EnvKind{}
	_, _, err := d.deliverUserGitHubToken(context.Background(), a, env, &cls, nil, nil, "test")
	require.NoError(t, err)
	assert.Equal(t, "ghu_1", env["GITHUB_TOKEN"])
	assert.Equal(t, api.EnvKindSecretInjected, cls["GITHUB_TOKEN"])
	assert.NotContains(t, env, "GH_TOKEN")
	assert.NotContains(t, env, "COPILOT_GITHUB_TOKEN")
	assert.Equal(t, "1", env["KEEP"])

	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	env = map[string]string{"GITHUB_TOKEN": "ghp_pat"}
	_, _, err = d.deliverUserGitHubToken(context.Background(), a, env, &cls, nil, nil, "test")
	require.Error(t, err)
	assert.NotContains(t, env, "GITHUB_TOKEN")
}

func TestUserModeDispatch_RefusesRolesWithoutRefreshScope(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
	for _, role := range []AgentRole{AgentRoleNone, AgentRoleReadOnly} {
		a := newUserModeAgent(t, e, []string{e.user.ID})
		a.AppliedConfig.AgentRole = string(role)
		env := map[string]string{}
		cls := map[string]api.EnvKind{}
		_, _, err := d.deliverUserGitHubToken(context.Background(), a, env, &cls, nil, nil, "test")
		require.ErrorIs(t, err, errUserModeRoleCannotRefresh, string(role))
		assert.NotContains(t, env, "GITHUB_TOKEN")
	}
	for _, role := range []AgentRole{AgentRoleBaseline, AgentRoleFull} {
		a := newUserModeAgent(t, e, []string{e.user.ID})
		a.AppliedConfig.AgentRole = string(role)
		env := map[string]string{}
		cls := map[string]api.EnvKind{}
		_, _, err := d.deliverUserGitHubToken(context.Background(), a, env, &cls, nil, nil, "test")
		require.NoError(t, err, string(role))
		assert.NotEmpty(t, env["GITHUB_TOKEN"])
	}
}

func TestUserMode_OAuthHostMismatchFailsClosed(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	a := newUserModeAgent(t, e, []string{e.user.ID})
	e.srv.config.GitHubAppConfig.OAuthAPIBaseURL = "https://api.github.com"
	e.srv.config.GitHubAppConfig.APIBaseURL = "https://ghes.example.com/api/v3"
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}

	env := map[string]string{"GITHUB_TOKEN": "ghp_pat"}
	cls := map[string]api.EnvKind{}
	_, _, err := d.deliverUserGitHubToken(context.Background(), a, env, &cls, nil, nil, "test")
	require.ErrorIs(t, err, errUserModeOAuthHostMismatch)
	assert.NotContains(t, env, "GITHUB_TOKEN")

	project := &store.Project{GitRemote: "https://ghes.example.com/o/r.git"}
	assert.False(t, e.srv.githubUserDefaultEligible(context.Background(), e.user.ID, project))
}

func TestUserModeToken_BoundToGrantIssuer(t *testing.T) {
	ctx := context.Background()
	const ghes = "https://ghes.example.com/api/v3"
	deliver := func(e *ghOAuthEnv, a *store.Agent) (map[string]string, error) {
		d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
		env := map[string]string{}
		cls := map[string]api.EnvKind{}
		_, _, err := d.deliverUserGitHubToken(ctx, a, env, &cls, nil, nil, "test")
		return env, err
	}

	t.Run("same instance binds the grant issuer", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		issuer := e.srv.normalizedAppAPIBase()
		assert.Equal(t, issuer, e.row().IssuerAPIBase)
		a := newUserModeAgent(t, e, []string{e.user.ID})
		a.AppliedConfig.GitHubUserTokenAPIBase = ""

		env, err := deliver(e, a)
		require.NoError(t, err)
		assert.Equal(t, "ghu_1", env["GITHUB_TOKEN"])
		assert.Equal(t, issuer, a.AppliedConfig.GitHubUserTokenAPIBase)
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusOK, code, body)
	})

	t.Run("switching both bases to GHES refuses the github.com grant", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		a := newUserModeAgent(t, e, []string{e.user.ID})
		e.srv.config.GitHubAppConfig.OAuthAPIBaseURL = ghes
		e.srv.config.GitHubAppConfig.APIBaseURL = ghes

		env, err := deliver(e, a)
		require.Error(t, err)
		assert.NotContains(t, env, "GITHUB_TOKEN")
		_, err = e.srv.EnsureFreshUserGitHubToken(ctx, e.user.ID)
		require.ErrorIs(t, err, ErrGitHubReauthRequired)
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusUnauthorized, code)
		assert.Contains(t, body, "github_reauth_required")
		assert.NotContains(t, body, "ghu_")
	})

	t.Run("empty issuer fails closed", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		row := e.row()
		ok, err := e.st.(store.UserGitHubOAuthStore).UpdateUserGitHubOAuth(ctx, e.user.ID, store.UserGitHubOAuthCond{Generation: row.Generation},
			store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
				AccessExpiresAt: *row.AccessTokenExpiresAt, RefreshExpiresAt: *row.RefreshTokenExpiresAt}})
		require.NoError(t, err)
		require.True(t, ok)
		a := newUserModeAgent(t, e, []string{e.user.ID})

		env, err := deliver(e, a)
		require.Error(t, err)
		assert.NotContains(t, env, "GITHUB_TOKEN")
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusUnauthorized, code)
		assert.Contains(t, body, "github_reauth_required")
	})
}
