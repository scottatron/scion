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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// newAgentWithPref creates an agent in a fresh project with the given token
// preference ("" = none).
func newAgentWithPref(t *testing.T, e *ghOAuthEnv, pref string, ancestry []string) *store.Agent {
	t.Helper()
	a := newUserModeAgent(t, e, ancestry)
	a.AppliedConfig.GitHubTokenPreference = pref
	require.NoError(t, e.st.UpdateAgent(context.Background(), a))
	return a
}

func heartbeatBody(t *testing.T, e *ghOAuthEnv, a *store.Agent) map[string]any {
	t.Helper()
	tok := e.srv.generateRecordedAgentToken(t, a.ID, a.ProjectID, []AgentTokenScope{ScopeAgentStatusUpdate}, []string{e.user.ID})
	rec := doRequestWithAgentToken(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/status", map[string]any{"heartbeat": true}, tok)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestUserModeRefresh_ErrorMatrix(t *testing.T) {
	t.Run("reauth_required is 401 github_reauth_required", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		a := newUserModeAgent(t, e, []string{e.user.ID})
		setAccessExpiry(t, e, time.Now().Add(time.Hour))
		e.gh.refreshErr = "bad_refresh_token"
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusUnauthorized, code)
		assert.Contains(t, body, "github_reauth_required")
		assert.NotContains(t, body, "ghr_")
	})
	t.Run("suspended origin user is 403", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		a := newUserModeAgent(t, e, []string{e.user.ID})
		u, err := e.st.GetUser(context.Background(), e.user.ID)
		require.NoError(t, err)
		u.Status = store.UserStatusSuspended
		require.NoError(t, e.st.UpdateUser(context.Background(), u))
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusForbidden, code)
		assert.NotContains(t, body, "ghu_")
	})
	t.Run("shell agent is 403", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		a := newUserModeAgent(t, e, []string{e.user.ID})
		a.HarnessConfig = config.ShellHarnessConfigName
		require.NoError(t, e.st.UpdateAgent(context.Background(), a))
		code, body := userModeRefresh(t, e, a, []string{e.user.ID})
		assert.Equal(t, http.StatusForbidden, code)
		assert.NotContains(t, body, "ghu_")
	})
	t.Run("non-user ancestor in chain is 403", func(t *testing.T) {
		e := newGHOAuthEnv(t)
		require.Equal(t, http.StatusFound, e.connect(e.user).Code)
		anc := newAgentWithPref(t, e, "", []string{e.user.ID})
		child := newUserModeAgent(t, e, []string{e.user.ID, anc.ID})
		code, body := userModeRefresh(t, e, child, []string{e.user.ID, anc.ID})
		assert.Equal(t, http.StatusForbidden, code)
		assert.NotContains(t, body, "ghu_")
	})
}

func TestUserModeRefresh_AllowProgenyChain(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	parent := newUserModeAgent(t, e, []string{e.user.ID})
	child := newUserModeAgent(t, e, []string{e.user.ID, parent.ID})
	code, body := userModeRefresh(t, e, child, []string{e.user.ID, parent.ID})
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "ghu_")
	assert.NotContains(t, body, "ghr_")

	mid := newAgentWithPref(t, e, DispatchAgentGitHubTokenInstallation, []string{e.user.ID, parent.ID})
	grand := newUserModeAgent(t, e, []string{e.user.ID, parent.ID, mid.ID})
	code, body = userModeRefresh(t, e, grand, []string{e.user.ID, parent.ID, mid.ID})
	assert.Equal(t, http.StatusForbidden, code)
	assert.NotContains(t, body, "ghu_")
}

func TestUserModeHeartbeat_GenerationSemantics(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	inst := newAgentWithPref(t, e, DispatchAgentGitHubTokenInstallation, []string{e.user.ID})
	assert.NotContains(t, heartbeatBody(t, e, inst), "github_token_generation")
	none := newAgentWithPref(t, e, "", []string{e.user.ID})
	assert.NotContains(t, heartbeatBody(t, e, none), "github_token_generation")

	a := newUserModeAgent(t, e, []string{e.user.ID})
	genBefore := e.row().Generation

	// An expired access token must not be rotated by a heartbeat.
	expireAccessToken(t, e)
	genBefore = e.row().Generation
	refreshesBefore := e.gh.refreshes
	out := heartbeatBody(t, e, a)
	assert.EqualValues(t, genBefore, out["github_token_generation"])
	assert.Equal(t, refreshesBefore, e.gh.refreshes, "heartbeat must not call GitHub")
	assert.Equal(t, genBefore, e.row().Generation, "heartbeat must not rotate")

	// A reauth_required transition bumps the generation, and the heartbeat
	// reports the bumped value (even though no token is held any more).
	e.gh.refreshErr = "bad_refresh_token"
	_, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubReauthRequired)
	after := e.row().Generation
	require.Greater(t, after, genBefore)
	out = heartbeatBody(t, e, a)
	assert.EqualValues(t, after, out["github_token_generation"])
}

func TestIsBlockedGitHubUserOAuthKey_Doors(t *testing.T) {
	cases := []struct {
		key          string
		blockedUser  bool
		blockedInsta bool
	}{
		{"GITHUB_TOKEN", true, true},
		{"GH_TOKEN", true, true},
		{"GH_ENTERPRISE_TOKEN", true, true},
		{"GITHUB_ENTERPRISE_TOKEN", true, true},
		{"SCION_USER_GITHUB_TOKEN", true, true},
		{"COPILOT_GITHUB_TOKEN", true, false},
		{"SCION_GITHUB_APP_CLIENT_SECRET", true, false},
		{"GITHUB_APP_CLIENT_SECRET", true, false},
		{"GITHUB_CLIENT_SECRET", true, false},
		{"github_oauth.refresh", true, false},
		{"github_oauth.", true, false},
		{"KEEP_ME", false, false},
		{"GITHUB_USER", false, false},
	}
	for _, c := range cases {
		t.Run(c.key, func(t *testing.T) {
			assert.Equal(t, c.blockedUser, isBlockedGitHubUserOAuthKey(c.key), "user agent")
			assert.Equal(t, c.blockedInsta, isBlockedInstallationGitHubEnvKey(c.key), "installation agent")
		})
	}
	// File-type secret doors close for user agents too.
	assert.True(t, isBlockedGitHubUserOAuthSecret(store.SecretTypeFile, "x", "~/.config/gh/hosts.yml"))
	assert.True(t, isBlockedGitHubUserOAuthSecret(store.SecretTypeEnvironment, "COPILOT_GITHUB_TOKEN", ""))
	assert.False(t, isBlockedGitHubUserOAuthSecret(store.SecretTypeEnvironment, "KEEP_ME", ""))
}

func TestUserModeDispatch_UnconnectedAndReauthFailClosed(t *testing.T) {
	for _, status := range []string{"unconnected", store.GitHubOAuthStatusReauthRequired} {
		t.Run(status, func(t *testing.T) {
			e := newGHOAuthEnv(t)
			if status != "unconnected" {
				require.Equal(t, http.StatusFound, e.connect(e.user).Code)
				setAccessExpiry(t, e, time.Now().Add(time.Hour))
				e.gh.refreshErr = "bad_refresh_token"
				_, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
				require.ErrorIs(t, err, ErrGitHubReauthRequired)
			}
			a := newUserModeAgent(t, e, []string{e.user.ID})
			d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
			req := &CredentialInjectionRequest{
				Agent:     a,
				Operation: "start",
				ResolvedEnv: map[string]string{
					"GITHUB_TOKEN": "ghs_installation", "GH_TOKEN": "ghp_pat",
				},
			}
			_, err := githubCredentialInjector{}.Inject(context.Background(), d, req)
			var ae *githubAuthRequiredError
			require.ErrorAs(t, err, &ae)
			assert.Equal(t, status, ae.Status)
			assert.NotContains(t, req.ResolvedEnv, "GITHUB_TOKEN", "no ghs_/PAT fallback")
			assert.NotContains(t, req.ResolvedEnv, "GH_TOKEN")
		})
	}
}

func TestUserModeCreate_UnconnectedIs409(t *testing.T) {
	e := newGHOAuthEnv(t)
	p := setupCreateAgentProject(t, e.st)

	// The default test principal has no GitHub connection.
	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents",
		map[string]any{"name": "um-new", "projectId": p.ID, "githubToken": "user"})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "github_auth_required", oauthErrCode(t, rec))
	assert.NotContains(t, rec.Body.String(), "ghs_")

	// The refusal rolls the create back instead of leaving the unstarted agent.
	res, err := e.st.ListAgents(context.Background(), store.AgentFilter{ProjectID: p.ID}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, res.Items, "refused create must not leave an agent behind")
}

func TestUserModeDispatch_LineageAndActiveOriginChecked(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
	inject := func(a *store.Agent) (map[string]string, error) {
		req := &CredentialInjectionRequest{Agent: a, Operation: "start", ResolvedEnv: map[string]string{}}
		_, err := githubCredentialInjector{}.Inject(context.Background(), d, req)
		return req.ResolvedEnv, err
	}

	parent := newUserModeAgent(t, e, []string{e.user.ID})
	child := newUserModeAgent(t, e, []string{e.user.ID, parent.ID})
	env, err := inject(child)
	require.NoError(t, err)
	assert.Equal(t, "ghu_1", env["GITHUB_TOKEN"])

	legacy := newAgentWithPref(t, e, "", []string{e.user.ID})
	bad := newUserModeAgent(t, e, []string{e.user.ID, legacy.ID})
	env, err = inject(bad)
	require.Error(t, err)
	assert.NotContains(t, env, "GITHUB_TOKEN")

	u, err := e.st.GetUser(context.Background(), e.user.ID)
	require.NoError(t, err)
	u.Status = store.UserStatusSuspended
	require.NoError(t, e.st.UpdateUser(context.Background(), u))
	env, err = inject(parent)
	require.Error(t, err)
	assert.NotContains(t, env, "GITHUB_TOKEN")
}

func TestUserModeLineage_RequiresLiveDelegationChainToOrigin(t *testing.T) {
	e := newGHOAuthEnv(t)
	ctx := context.Background()
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}
	inject := func(a *store.Agent) error {
		req := &CredentialInjectionRequest{Agent: a, Operation: "start", ResolvedEnv: map[string]string{}}
		_, err := githubCredentialInjector{}.Inject(ctx, d, req)
		return err
	}

	ok := newUserModeAgent(t, e, []string{e.user.ID})
	code, body := userModeRefresh(t, e, ok, []string{e.user.ID})
	require.Equal(t, http.StatusOK, code, body)
	require.NoError(t, inject(ok))

	// Reincarnation by another user re-records the delegator but leaves
	// Ancestry=[origin].
	hijacked := newUserModeAgent(t, e, []string{e.user.ID})
	edges, err := e.st.GetDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, hijacked.ID)
	require.NoError(t, err)
	require.Len(t, edges, 1)
	_, err = e.st.DeactivateDelegationEdge(ctx, store.DelegationPrincipalAgent, hijacked.ID, edges[0].ID, store.Deactivation{Cause: store.EdgeDeactivationReincarnateReplaced, OpID: "op"})
	require.NoError(t, err)
	recordImageTestDelegationEdge(t, e.st, store.DelegationPrincipalUser, api.NewUUID(), store.DelegationPrincipalAgent, hijacked.ID, hijacked.ProjectID)

	code, body = userModeRefresh(t, e, hijacked, []string{e.user.ID})
	assert.Equal(t, http.StatusForbidden, code)
	assert.NotContains(t, body, "ghu_")
	err = inject(hijacked)
	require.Error(t, err)
	assert.ErrorIs(t, err, errUserModeLineage)

	// No live edge at all denies too.
	orphan := newUserModeAgent(t, e, []string{e.user.ID})
	oe, err := e.st.GetDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, orphan.ID)
	require.NoError(t, err)
	_, err = e.st.DeactivateDelegationEdge(ctx, store.DelegationPrincipalAgent, orphan.ID, oe[0].ID, store.Deactivation{Cause: store.EdgeDeactivationReincarnateReplaced, OpID: "op"})
	require.NoError(t, err)
	assert.ErrorIs(t, verifyUserModeLineage(ctx, e.st, orphan), errUserModeLineage)
}

func TestUserModeCreate_ChildOfNonUserParentCannotBecomeUser(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	p := setupCreateAgentProject(t, e.st)
	parent := &store.Agent{
		ID: api.NewUUID(), Slug: "legacy-parent", Name: "legacy-parent", ProjectID: p.ID,
		CreatedBy: e.user.ID, Ancestry: []string{e.user.ID},
		AppliedConfig: &store.AgentAppliedConfig{},
	}
	require.NoError(t, e.st.CreateAgent(context.Background(), parent))
	tok := e.srv.generateRecordedAgentToken(t, parent.ID, parent.ProjectID, []AgentTokenScope{ScopeAgentCreate}, []string{e.user.ID})
	rec := doRequestWithAgentToken(t, e.srv, http.MethodPost, "/api/v1/agents",
		map[string]any{"name": "kid", "projectId": parent.ProjectID, "githubToken": "user"}, tok)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "ghu_")
}

func TestUserModeRefresh_CutoffSurvivesUnreadableOAuthConfig(t *testing.T) {
	for _, status := range []string{"unconnected", "revoking", store.GitHubOAuthStatusReauthRequired} {
		t.Run(status, func(t *testing.T) {
			e := newGHOAuthEnv(t)
			if status != "unconnected" {
				require.Equal(t, http.StatusFound, e.connect(e.user).Code)
				row := e.row()
				st := store.GitHubOAuthStatusReauthRequired
				if status == "revoking" {
					st = store.GitHubOAuthStatusRevoking
				}
				ok, err := e.srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), e.user.ID,
					store.UserGitHubOAuthCond{Generation: row.Generation}, store.UserGitHubOAuthPatch{Status: st})
				require.NoError(t, err)
				require.True(t, ok)
			}
			a := newUserModeAgent(t, e, []string{e.user.ID})
			e.srv.cipher = nil // OAuth secret no longer readable

			_, err := e.srv.EnsureFreshUserGitHubToken(context.Background(), e.user.ID)
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrGitHubOAuthNotConfigured)

			code, body := userModeRefresh(t, e, a, []string{e.user.ID})
			assert.Equal(t, http.StatusUnauthorized, code, body)
			assert.NotContains(t, body, "ghu_")
		})
	}
}

func TestUserModeCreate_AutomaticDefaultOnlyForRefreshCapableRoles(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	p := setupCreateAgentProject(t, e.st)
	grantProjectRole(t, e.st, e.user.ID, p.ID, store.ProjectRoleMember)
	p.GitRemote = "https://github.test/acme/widgets.git"
	require.NoError(t, e.st.UpdateProject(context.Background(), p))

	create := func(name string, extra map[string]any) *store.Agent {
		body := map[string]any{"name": name, "projectId": p.ID, "agentRole": nil}
		delete(body, "agentRole")
		for k, v := range extra {
			body[k] = v
		}
		rec := doRequestAsUser(t, e.srv, e.user, http.MethodPost, "/api/v1/agents", body)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var resp struct {
			Agent *store.Agent `json:"agent"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		a, err := e.st.GetAgent(context.Background(), resp.Agent.ID)
		require.NoError(t, err)
		return a
	}

	for _, role := range []AgentRole{AgentRoleNone, AgentRoleReadOnly} {
		a := create("um-"+string(role), map[string]any{"agentRole": string(role)})
		assert.NotEqual(t, DispatchAgentGitHubTokenUser, a.AppliedConfig.GitHubTokenPreference, role)
	}

	a := create("um-baseline", map[string]any{"agentRole": string(AgentRoleBaseline)})
	assert.Equal(t, DispatchAgentGitHubTokenUser, a.AppliedConfig.GitHubTokenPreference)
}

// A fatal injector failure aborts before any broker request, so a start's
// unconfirmed claim and a create's agent are released.
func TestUserModeDispatch_FatalInjectorErrorIsRequestNotSent(t *testing.T) {
	e := newGHOAuthEnv(t)
	a := newUserModeAgent(t, e, []string{e.user.ID})
	d := &HTTPAgentDispatcher{store: e.st, userGitHubTokens: e.srv.EnsureFreshUserGitHubToken, githubAppAPIBase: e.srv.normalizedAppAPIBase}

	_, err := d.buildStartEnv(context.Background(), a, "start", mintSiteStart)
	var ae *githubAuthRequiredError
	require.ErrorAs(t, err, &ae)
	assert.ErrorIs(t, err, errStartRequestNotSent)

	_, err = d.buildCreateRequestFor(context.Background(), a, "create", failOnSecretResolutionError)
	require.ErrorAs(t, err, &ae)
	assert.ErrorIs(t, err, errStartRequestNotSent)
}

// A reauthorization refusal raised while the create is being dispatched rolls
// the agent back (both the plain and env-gather create paths) and still
// answers 409 github_auth_required.
func TestUserModeCreate_DispatchReauthRefusalRollsBack(t *testing.T) {
	for _, gatherEnv := range []bool{false, true} {
		t.Run(fmt.Sprintf("gatherEnv=%v", gatherEnv), func(t *testing.T) {
			refusal := fmt.Errorf("DispatchAgentCreate: %w (%w)",
				&githubAuthRequiredError{Status: store.GitHubOAuthStatusReauthRequired}, errStartRequestNotSent)
			srv, s, project := setupCreateAgentServer(t, &gatherCreateFailDispatcher{err: refusal})

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name: "um-reauth", ProjectID: project.ID, Task: "do something", GatherEnv: gatherEnv,
			})
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			assert.Equal(t, "github_auth_required", oauthErrCode(t, rec))

			res, err := s.ListAgents(context.Background(), store.AgentFilter{ProjectID: project.ID}, store.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, res.Items, "refused create must not leave an agent behind")
		})
	}
}

// gatherCreateFailDispatcher fails the create dispatch that both create paths use.
type gatherCreateFailDispatcher struct {
	createAgentDispatcher
	err error
}

func (d *gatherCreateFailDispatcher) DispatchAgentCreateWithGather(context.Context, *store.Agent) (*CreateDispatchResult, error) {
	return nil, d.err
}
