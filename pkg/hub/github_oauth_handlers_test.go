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
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/secretenvelope"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// fakeOAuthGitHub is an httptest-free RoundTripper standing in for github.com and
// api.github.com. It never prints token values.
type fakeOAuthGitHub struct {
	mu sync.Mutex

	seq        int
	exchanges  int
	refreshes  int
	userCalls  int
	revoked    []string // "grant:<ghu>" / "token:<ghu>"
	profile    githubProfile
	revokeCode int
	refreshErr string // OAuth error code returned on refresh
	tokenCode  int    // overrides the token endpoint HTTP status when non-zero
	badGrant   bool   // token endpoint returns a response parseGrant rejects

	inflightExchanges    int
	maxInflightExchanges int

	challenge    string     // S256 code_challenge from the last authorize redirect
	lastExchange url.Values // form of the last authorization-code exchange
}

func newFakeOAuthGitHub() *fakeOAuthGitHub {
	return &fakeOAuthGitHub{profile: githubProfile{ID: 101, Login: "octo", Name: "Octo"}, revokeCode: http.StatusNoContent}
}

func (f *fakeOAuthGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
	}
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/login/oauth/access_token":
		raw, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(raw))
		if f.tokenCode != 0 {
			return reply(f.tokenCode, "")
		}
		if form.Get("grant_type") == "refresh_token" {
			f.refreshes++
			if f.refreshErr != "" {
				return reply(200, fmt.Sprintf(`{"error":%q}`, f.refreshErr))
			}
		} else {
			f.exchanges++
			f.lastExchange = form
			if form.Get("code") == "bad" {
				return reply(200, `{"error":"bad_verification_code"}`)
			}
			sum := sha256.Sum256([]byte(form.Get("code_verifier")))
			if form.Get("client_secret") != "client-secret-value" || form.Get("client_id") != "Iv1.test" ||
				form.Get("redirect_uri") != "https://hub.test/api/v1/github-oauth/callback" ||
				(f.challenge != "" && base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge) {
				return reply(200, `{"error":"incorrect_client_credentials"}`)
			}
		}
		f.seq++
		if f.badGrant {
			return reply(200, fmt.Sprintf(`{"access_token":"ghu_%d","refresh_token":"","expires_in":0}`, f.seq))
		}
		if form.Get("grant_type") != "refresh_token" {
			// Widen the window so an unserialized exchange would overlap.
			f.inflightExchanges++
			f.maxInflightExchanges = max(f.maxInflightExchanges, f.inflightExchanges)
			f.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
			f.mu.Lock()
			f.inflightExchanges--
		}
		return reply(200, fmt.Sprintf(`{"access_token":"ghu_%d","refresh_token":"ghr_%d","expires_in":28800,"refresh_token_expires_in":15811200}`, f.seq, f.seq))
	case req.Method == http.MethodGet && req.URL.Path == "/user":
		f.userCalls++
		b, _ := json.Marshal(f.profile)
		return reply(200, string(b))
	case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, "/applications/"):
		raw, _ := io.ReadAll(req.Body)
		var body struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.Unmarshal(raw, &body)
		kind := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		f.revoked = append(f.revoked, kind+":"+body.AccessToken)
		return reply(f.revokeCode, "")
	}
	return reply(404, "")
}

func (f *fakeOAuthGitHub) revokes(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.revoked {
		if strings.HasPrefix(r, kind+":") {
			n++
		}
	}
	return n
}

type ghOAuthEnv struct {
	t    *testing.T
	srv  *Server
	st   store.Store
	gh   *fakeOAuthGitHub
	user *store.User
}

func setGitHubUserOAuthExperiment(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.GitHubUserOAuth {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
	require.NoError(t, err)
	srv.mu.Lock()
	srv.experiments = reg
	srv.mu.Unlock()
}

func newGHOAuthEnv(t *testing.T) *ghOAuthEnv {
	t.Helper()
	srv, st := testServer(t)
	setGitHubUserOAuthExperiment(t, srv, true)
	secretPath := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secretPath, []byte("client-secret-value\n"), 0o600))
	srv.cipher = ciphertest.Legacy()
	srv.config.GitHubAppConfig = GitHubAppServerConfig{
		AppID: 7, OAuthClientID: "Iv1.test", OAuthClientSecretPath: secretPath,
		OAuthRedirectURL: "https://hub.test/api/v1/github-oauth/callback", OAuthAPIBaseURL: "https://api.github.test", APIBaseURL: "https://api.github.test",
	}
	gh := newFakeOAuthGitHub()
	srv.githubOAuthClient = &http.Client{Transport: gh}
	githubOAuthCommitRetryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	id := tid("oauth-user")
	createTestUserWithRole(t, st, id, "oauth@test.dev", store.UserRoleMember, store.SystemRoleHubMember)
	u, err := st.GetUser(context.Background(), id)
	require.NoError(t, err)
	return &ghOAuthEnv{t: t, srv: srv, st: st, gh: gh, user: u}
}

func (e *ghOAuthEnv) do(user *store.User, method, path, cookie string, headers map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	tok, _, _, err := e.srv.userTokenService.GenerateTokenPair(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
	require.NoError(e.t, err)
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: githubOAuthStateCookie, Value: cookie})
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *ghOAuthEnv) authorize(user *store.User, returnTo string) (cookie, state string, rec *httptest.ResponseRecorder) {
	e.t.Helper()
	p := "/api/v1/github-oauth/authorize"
	if returnTo != "" {
		p += "?return_to=" + url.QueryEscape(returnTo)
	}
	rec = e.do(user, http.MethodGet, p, "", nil)
	if rec.Code != http.StatusFound {
		return "", "", rec
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == githubOAuthStateCookie {
			cookie = c.Value
		}
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(e.t, err)
	e.gh.mu.Lock()
	e.gh.challenge = loc.Query().Get("code_challenge")
	e.gh.mu.Unlock()
	return cookie, loc.Query().Get("state"), rec
}

func (e *ghOAuthEnv) callback(user *store.User, cookie, state, code string) *httptest.ResponseRecorder {
	return e.do(user, http.MethodGet, "/api/v1/github-oauth/callback?code="+code+"&state="+url.QueryEscape(state), cookie, map[string]string{"Accept": "application/json"})
}

// connect runs authorize+callback for the profile currently set on the fake.
func (e *ghOAuthEnv) connect(user *store.User) *httptest.ResponseRecorder {
	e.t.Helper()
	cookie, state, rec := e.authorize(user, "")
	require.Equal(e.t, http.StatusFound, rec.Code, rec.Body.String())
	return e.callback(user, cookie, state, "good")
}

func (e *ghOAuthEnv) row() *store.UserGitHubOAuth {
	e.t.Helper()
	r, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), e.user.ID)
	require.NoError(e.t, err)
	return r
}

func oauthErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code
}

func TestGitHubOAuth_AuthorizeReturnToVectors(t *testing.T) {
	e := newGHOAuthEnv(t)
	for _, bad := range []string{"//evil.test", "/\\evil.test", "https://evil.test", "javascript:alert(1)", "/ok\r\nSet-Cookie: x=1", "relative"} {
		rec := e.do(e.user, http.MethodGet, "/api/v1/github-oauth/authorize?return_to="+url.QueryEscape(bad), "", nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, bad)
		assert.Equal(t, "invalid_request", oauthErrCode(t, rec), bad)
	}
	cookie, state, rec := e.authorize(e.user, "/profile/github")
	require.Equal(t, http.StatusFound, rec.Code)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	assert.Equal(t, "S256", loc.Query().Get("code_challenge_method"))
	assert.NotEmpty(t, cookie)
	assert.NotEmpty(t, state)
}

func TestGitHubOAuth_CallbackRejectsBadState(t *testing.T) {
	e := newGHOAuthEnv(t)
	cookie, state, _ := e.authorize(e.user, "")
	other := &store.User{ID: tid("other"), Email: "other@test.dev", Role: store.UserRoleMember}
	createTestUserWithRole(t, e.st, other.ID, other.Email, store.UserRoleMember, store.SystemRoleHubMember)

	key, _, ok := e.srv.githubOAuthCookieKey()
	require.True(t, ok)
	expired := signOAuthState(key, githubOAuthStatePayload{State: state, Verifier: "v", UserID: e.user.ID, ReturnTo: "/", Expires: time.Now().Add(-time.Minute).Unix()})
	foreign := signOAuthState(key, githubOAuthStatePayload{State: state, Verifier: "v", UserID: other.ID, ReturnTo: "/", Expires: time.Now().Add(time.Minute).Unix()})

	cases := map[string]struct{ cookie, state string }{
		"missing cookie": {"", state},
		"forged":         {cookie + "x", state},
		"expired":        {expired, state},
		"foreign user":   {foreign, state},
		"state mismatch": {cookie, state + "x"},
	}
	for name, c := range cases {
		rec := e.callback(e.user, c.cookie, c.state, "good")
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Equal(t, "invalid_state", oauthErrCode(t, rec), name)
	}
	assert.Zero(t, e.gh.exchanges, "no GitHub call on invalid state")
}

func TestGitHubOAuth_ConnectPersistsSealedTokensAndBumpsGeneration(t *testing.T) {
	e := newGHOAuthEnv(t)
	rec := e.connect(e.user)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.Equal(t, "/profile/github", rec.Header().Get("Location"))

	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusConnected, row.Status)
	assert.EqualValues(t, 1, row.Generation)
	assert.Equal(t, "octo", row.GitHubLogin)
	assert.EqualValues(t, 101, row.GitHubUserID)
	assert.Equal(t, "101+octo@users.noreply.github.com", row.NoreplyEmail)
	for _, enc := range []string{row.AccessTokenEnc, row.RefreshTokenEnc} {
		assert.NotEmpty(t, enc)
		assert.NotContains(t, enc, "ghu_")
		assert.NotContains(t, enc, "ghr_")
	}
	access, err := e.srv.cipher.Decrypt(row.AccessTokenEnc)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(access, "ghu_"))

	st := e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil)
	require.Equal(t, http.StatusOK, st.Code)
	assert.NotContains(t, st.Body.String(), "ghu_")
	assert.NotContains(t, st.Body.String(), "ghr_")
	assert.Contains(t, st.Body.String(), `"connected":true`)

	rec = e.connect(e.user)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.EqualValues(t, 2, e.row().Generation)
	assert.Equal(t, 1, e.gh.revokes("token"), "old ghu_ revoked best-effort on reconnect")
}

func TestGitHubOAuth_AccountMismatch(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	before := e.row()

	e.gh.profile = githubProfile{ID: 202, Login: "mallory"}
	rec := e.connect(e.user)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "github_account_mismatch", oauthErrCode(t, rec))
	assert.Equal(t, 1, e.gh.revokes("token"), "only the new token is revoked")
	assert.Zero(t, e.gh.revokes("grant"), "the app grant is account-wide, so it must not be revoked")
	after := e.row()
	assert.Equal(t, before.Generation, after.Generation)
	assert.Equal(t, before.AccessTokenEnc, after.AccessTokenEnc)
	assert.Equal(t, "octo", after.GitHubLogin)

	// After disconnect a different account is fine unless a live user agent exists.
	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	proj := &store.Project{ID: api.NewUUID(), Name: "p-" + api.NewUUID()[:8], Slug: "p-" + api.NewUUID()[:8]}
	require.NoError(t, e.st.CreateProject(context.Background(), proj))
	parent := &store.Agent{ID: api.NewUUID(), Name: "a1", Slug: "a1", ProjectID: proj.ID, CreatedBy: e.user.ID, Phase: "running",
		AppliedConfig: &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenUser}}
	require.NoError(t, e.st.CreateAgent(context.Background(), parent))
	child := &store.Agent{ID: api.NewUUID(), Name: "a2", Slug: "a2", ProjectID: proj.ID, CreatedBy: parent.ID, Ancestry: []string{e.user.ID, parent.ID}, Phase: "running",
		AppliedConfig: &store.AgentAppliedConfig{GitHubTokenPreference: DispatchAgentGitHubTokenUser}}
	require.NoError(t, e.st.CreateAgent(context.Background(), child))

	rec = e.connect(e.user)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "github_account_mismatch", oauthErrCode(t, rec))
	assert.Contains(t, rec.Body.String(), "running_agents")

	// Stopping only the parent leaves the --allow-progeny descendant live.
	e.stopAgent(parent.ID)
	assert.Equal(t, http.StatusConflict, e.connect(e.user).Code)

	e.stopAgent(child.ID)
	assert.Equal(t, http.StatusFound, e.connect(e.user).Code)
	assert.Equal(t, "mallory", e.row().GitHubLogin)
}

func TestGitHubOAuth_DisconnectPersistsRevokingBeforeGitHubCall(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	genConnected := e.row().Generation

	var seen *store.UserGitHubOAuth
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{BeforeGitHubCall: func(op string) {
		if op == "revoke_grant" {
			seen, _ = e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), e.user.ID)
		}
	}}
	rec := e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil)
	require.Equal(t, http.StatusNoContent, rec.Code)

	require.NotNil(t, seen)
	assert.Equal(t, store.GitHubOAuthStatusRevoking, seen.Status)
	assert.Equal(t, genConnected+1, seen.Generation)

	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, row.Status)
	assert.Empty(t, row.AccessTokenEnc)
	assert.Empty(t, row.RefreshTokenEnc)
	assert.Equal(t, genConnected+1, row.Generation, "generation retained across wipe")
	assert.EqualValues(t, 101, row.GitHubUserID, "last linked identity retained")
}

func TestGitHubOAuth_DisconnectRevoke5xxIsRetriedBySweep(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	e.gh.revokeCode = http.StatusBadGateway
	rec := e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "github_revoke_pending", oauthErrCode(t, rec))
	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusRevoking, row.Status)
	assert.NotEmpty(t, row.AccessTokenEnc, "tokens kept until revoke confirmed")

	// Callback while revoking is refused and its fresh token revoked.
	cookie, state, arec := e.authorize(e.user, "")
	assert.Equal(t, http.StatusConflict, arec.Code)
	assert.Equal(t, "github_disconnect_pending", oauthErrCode(t, arec))
	_, _ = cookie, state
	key, _, _ := e.srv.githubOAuthCookieKey()
	forged := signOAuthState(key, githubOAuthStatePayload{State: "s", Verifier: "v", UserID: e.user.ID, ReturnTo: "/", Expires: time.Now().Add(time.Minute).Unix()})
	crec := e.callback(e.user, forged, "s", "good")
	assert.Equal(t, http.StatusConflict, crec.Code)
	assert.Equal(t, "github_disconnect_pending", oauthErrCode(t, crec))
	assert.Equal(t, store.GitHubOAuthStatusRevoking, e.row().Status)

	e.gh.mu.Lock()
	e.gh.revokeCode = http.StatusNoContent
	e.gh.mu.Unlock()
	prevAge := githubOAuthRevokeSweepAge
	githubOAuthRevokeSweepAge = -time.Minute
	t.Cleanup(func() { githubOAuthRevokeSweepAge = prevAge })
	e.srv.sweepRevokingGitHubOAuth(context.Background())
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, e.row().Status)
	assert.Empty(t, e.row().AccessTokenEnc)
}

func TestGitHubOAuth_DisconnectExpiredAccessTokenRotatesOnce(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	expireAccessToken(t, e)

	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	assert.Equal(t, 1, e.gh.refreshes, "exactly one prerequisite rotation")
	assert.Equal(t, 1, e.gh.revokes("grant"))
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, e.row().Status)
}

func TestGitHubOAuth_DisconnectBadRefreshTokenGoesUnconnected(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	expireAccessToken(t, e)
	e.gh.refreshErr = "bad_refresh_token"

	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	assert.Equal(t, 0, e.gh.revokes("grant"))
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, e.row().Status)
}

func TestGitHubOAuth_ConcurrentConnectDisconnectKeepsGenerationMonotonic(t *testing.T) {
	e := newGHOAuthEnv(t)
	cfg, herr := e.srv.githubOAuthReady()
	require.Nil(t, herr)
	ctx := context.Background()

	// Invariant: a generation never maps to two different access tokens, and
	// the generation never moves backwards.
	var mu sync.Mutex
	tokenAtGen := map[int64]string{}
	var last int64
	observe := func() {
		r, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(ctx, e.user.ID)
		if err != nil {
			return
		}
		plain := ""
		if r.AccessTokenEnc != "" {
			plain, _ = e.srv.cipher.Decrypt(r.AccessTokenEnc)
		}
		mu.Lock()
		defer mu.Unlock()
		if prev, ok := tokenAtGen[r.Generation]; ok && plain != "" && prev != "" && prev != plain {
			t.Errorf("generation %d maps to two different access tokens", r.Generation)
		}
		if plain != "" {
			tokenAtGen[r.Generation] = plain
		}
		if r.Generation < last {
			t.Errorf("generation went backwards: %d < %d", r.Generation, last)
		}
		last = max(last, r.Generation)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				observe()
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = e.srv.connectGitHubOAuth(ctx, cfg, e.user.ID, "good", "verifier")
			} else {
				_ = e.srv.disconnectGitHubOAuth(ctx, cfg, e.user.ID)
			}
			observe()
		}(i)
	}
	wg.Wait()
	close(stop)
	<-done
	observe()

	row := e.row()
	assert.Contains(t, []string{store.GitHubOAuthStatusConnected, store.GitHubOAuthStatusUnconnected}, row.Status)
	if row.Status == store.GitHubOAuthStatusUnconnected {
		assert.Empty(t, row.AccessTokenEnc)
	}
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	assert.Equal(t, 1, e.gh.maxInflightExchanges, "per-user lock must serialize exchanges")
}

func TestGitHubOAuth_CipherDisabledStoresNothing(t *testing.T) {
	e := newGHOAuthEnv(t)
	cookie, state, rec := e.authorize(e.user, "")
	require.Equal(t, http.StatusFound, rec.Code)
	e.srv.cipher = nil

	crec := e.callback(e.user, cookie, state, "good")
	assert.Equal(t, http.StatusServiceUnavailable, crec.Code)
	assert.Equal(t, "github_oauth_not_configured", oauthErrCode(t, crec))
	assert.Zero(t, e.gh.exchanges)
	_, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), e.user.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	st := e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil)
	assert.Contains(t, st.Body.String(), `"configured":false`)
}

func TestGitHubOAuth_StatusShowsGrantWhenMisconfigured(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	e.srv.cipher = nil

	st := e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil)
	require.Equal(t, http.StatusOK, st.Code)
	assert.Contains(t, st.Body.String(), `"configured":false`)
	assert.Contains(t, st.Body.String(), `"status":"connected"`)
	assert.Contains(t, st.Body.String(), `"generation":1`)
}

func TestGitHubOAuth_AgentIdentityForbidden(t *testing.T) {
	e := newGHOAuthEnv(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/github-oauth/status", nil)
	req = req.WithContext(agentCtx(req.Context(), &store.Agent{ID: api.NewUUID(), CreatedBy: e.user.ID}))
	rec := httptest.NewRecorder()
	e.srv.mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestGitHubOAuth_ScopedTokensRejected(t *testing.T) {
	e := newGHOAuthEnv(t)
	identity := NewScopedUserIdentity(
		NewAuthenticatedUser(e.user.ID, e.user.Email, e.user.DisplayName, e.user.Role, "api"),
		"project-scoped",
		[]string{"github_oauth:read"},
	)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/github-oauth/authorize"},
		{http.MethodGet, "/api/v1/github-oauth/callback"},
		{http.MethodGet, "/api/v1/github-oauth/status"},
		{http.MethodDelete, "/api/v1/github-oauth"},
	} {
		req := httptest.NewRequest(route.method, route.path, nil)
		req = req.WithContext(contextWithIdentity(req.Context(), identity))
		rec := httptest.NewRecorder()
		e.srv.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, route.path)
		reason, credential := sessionOnlyDetailsOf(rec)
		assert.Equal(t, "INTERACTIVE_STATE", reason, route.path)
		assert.Equal(t, "session_required", credential, route.path)
	}
}

func expireAccessToken(t *testing.T, e *ghOAuthEnv) {
	t.Helper()
	row := e.row()
	future := time.Now().Add(30 * 24 * time.Hour)
	ok, err := e.srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), e.user.ID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: row.IssuerAPIBase, AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
			AccessExpiresAt: time.Now().Add(-time.Minute), RefreshExpiresAt: future}})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestGitHubOAuth_StatusLifecycleAndNoTokenLeak(t *testing.T) {
	e := newGHOAuthEnv(t)
	st := e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil)
	require.Equal(t, http.StatusOK, st.Code)
	assert.Contains(t, st.Body.String(), `"status":"unconnected"`)

	crec := e.connect(e.user)
	require.Equal(t, http.StatusFound, crec.Code)
	st = e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil)
	require.Equal(t, http.StatusOK, st.Code)
	body := st.Body.String()
	assert.Contains(t, body, `"status":"connected"`)
	assert.Contains(t, body, `"github_login":"octo"`)
	for _, secret := range []string{"ghu_", "ghr_", "client-secret-value"} {
		assert.NotContains(t, body, secret)
		assert.NotContains(t, crec.Body.String(), secret)
	}

	for _, p := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/github-oauth/status"},
		{http.MethodGet, "/api/v1/github-oauth/authorize"},
		{http.MethodDelete, "/api/v1/github-oauth"},
	} {
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, httptest.NewRequest(p.method, p.path, nil))
		assert.Equal(t, http.StatusUnauthorized, rec.Code, p.path)
	}
}

func (e *ghOAuthEnv) stopAgent(id string) {
	e.t.Helper()
	a, err := e.st.GetAgent(context.Background(), id)
	require.NoError(e.t, err)
	a.Phase = "stopped"
	require.NoError(e.t, e.st.UpdateAgent(context.Background(), a))
}

func TestGitHubOAuth_ExperimentOffHidesConnectRoutesOnly(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setGitHubUserOAuthExperiment(t, e.srv, false)

	assert.Equal(t, http.StatusNotFound, e.do(e.user, http.MethodGet, "/api/v1/github-oauth/authorize", "", nil).Code)
	assert.Equal(t, http.StatusNotFound, e.callback(e.user, "x", "s", "good").Code)
	assert.Equal(t, http.StatusOK, e.do(e.user, http.MethodGet, "/api/v1/github-oauth/status", "", nil).Code)
	assert.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
}

func TestGitHubOAuth_DisconnectRevoke401KeepsRevoking(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	e.gh.revokeCode = http.StatusUnauthorized
	rec := e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "github_revoke_pending", oauthErrCode(t, rec))
	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusRevoking, row.Status)
	assert.NotEmpty(t, row.AccessTokenEnc)
}

func TestGitHubOAuth_DisconnectDecryptFailureKeepsCiphertext(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	row := e.row()
	// A v2 envelope naming a key the ring lacks; bare plaintext would pass through the legacy cipher.
	undecryptable := secretenvelope.FormatV2Value("nokey", []byte("0123456789abcdef0123456789abcdef"))
	ok, err := e.srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), e.user.ID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: row.IssuerAPIBase, AccessEnc: undecryptable, RefreshEnc: row.RefreshTokenEnc,
			AccessExpiresAt: time.Now().Add(time.Hour), RefreshExpiresAt: time.Now().Add(24 * time.Hour)}})
	require.NoError(t, err)
	require.True(t, ok)

	rec := e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	got := e.row()
	assert.Equal(t, store.GitHubOAuthStatusRevoking, got.Status)
	assert.Equal(t, undecryptable, got.AccessTokenEnc, "ciphertext kept for a retry after key repair")
	assert.Equal(t, row.RefreshTokenEnc, got.RefreshTokenEnc)
	assert.Zero(t, e.gh.revokes("grant"))
}

func TestGitHubOAuth_SealFailureAfterExchangeRevokesNewToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	cookie, state, rec := e.authorize(e.user, "")
	require.Equal(t, http.StatusFound, rec.Code)
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{BeforeGitHubCall: func(op string) {
		if op == "user" {
			e.srv.cipher = nil
		}
	}}

	crec := e.callback(e.user, cookie, state, "good")
	assert.GreaterOrEqual(t, crec.Code, 500)
	assert.Equal(t, 1, e.gh.exchanges)
	assert.Equal(t, 1, e.gh.revokes("token")+e.gh.revokes("grant"), "token minted by the exchange is revoked")
	row, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, row.Status, "nothing sealed or connected")
	assert.Empty(t, row.AccessTokenEnc)
}

func TestGitHubOAuth_SweepSkipsRowReconnectedSinceSnapshot(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	stale := e.row().Generation + 1 // the generation a revoking snapshot would carry

	cfg, herr := e.srv.githubOAuthReady()
	require.Nil(t, herr)
	err := e.srv.disconnectGitHubOAuthExpecting(context.Background(), cfg, e.user.ID, &stale)
	require.NoError(t, err)
	assert.Equal(t, store.GitHubOAuthStatusConnected, e.row().Status, "connected row untouched by a stale sweep")
	assert.Zero(t, e.gh.revokes("grant"))
}

func TestGitHubOAuth_ExchangeSendsVerifierRedirectAndSecret(t *testing.T) {
	e := newGHOAuthEnv(t)
	rec := e.connect(e.user)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	require.NotEmpty(t, e.gh.challenge)
	form := e.gh.lastExchange
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	assert.Equal(t, e.gh.challenge, base64.RawURLEncoding.EncodeToString(sum[:]), "code_verifier matches the S256 challenge")
	assert.Equal(t, "https://hub.test/api/v1/github-oauth/callback", form.Get("redirect_uri"))
	assert.Equal(t, "client-secret-value", form.Get("client_secret"))
}

func TestGitHubOAuth_StateCookieAttributes(t *testing.T) {
	e := newGHOAuthEnv(t)
	_, _, rec := e.authorize(e.user, "")
	require.Equal(t, http.StatusFound, rec.Code)
	var set *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == githubOAuthStateCookie {
			set = c
		}
	}
	require.NotNil(t, set)
	assert.True(t, set.HttpOnly)
	assert.True(t, set.Secure)
	assert.Equal(t, http.SameSiteLaxMode, set.SameSite)
	assert.Equal(t, githubOAuthCookiePath, set.Path)
	assert.Positive(t, set.MaxAge)

	cb := e.callback(e.user, set.Value, "wrong", "good")
	var cleared *http.Cookie
	for _, c := range cb.Result().Cookies() {
		if c.Name == githubOAuthStateCookie {
			cleared = c
		}
	}
	require.NotNil(t, cleared, "state cookie is cleared on callback")
	assert.Equal(t, githubOAuthCookiePath, cleared.Path)
	assert.Negative(t, cleared.MaxAge)
	assert.True(t, cleared.HttpOnly && cleared.Secure)
}

func TestGitHubOAuth_ManagedKeyringCookieKey(t *testing.T) {
	e := newGHOAuthEnv(t)
	clk := &jkClock{t: jkT0}
	ring := jkRing(t, "versioned", "gen2", []string{"legacy"},
		jkEntry{id: "legacy", secret: jkLegacySecret, signUntil: jkAt(time.Hour), verifyUntl: jkAt(2 * time.Hour)},
		jkEntry{id: "gen2", secret: jkGen2Secret})
	e.srv.userTokenService = jkUserSvc(t, ring, clk, UserTokenConfig{})

	key, kid, ok := e.srv.githubOAuthCookieKey()
	require.True(t, ok)
	assert.Equal(t, "gen2", kid, "cookie signed under the active ring key")
	payload := githubOAuthStatePayload{State: "s", Verifier: "v", UserID: "u", ReturnTo: "/", Expires: clk.t.Add(time.Minute).Unix(), Kid: kid}
	got, ok := e.srv.verifyOAuthState(signOAuthState(key, payload), clk.t)
	require.True(t, ok)
	assert.Equal(t, "v", got.Verifier)

	// A cookie signed under the still-verifiable previous generation survives rotation.
	payload.Kid = "legacy"
	us := e.srv.userTokenService
	legacy := us.ring.ring.Candidates(us.ring.purpose, "legacy", clk.t)
	require.Len(t, legacy, 1)
	_, ok = e.srv.verifyOAuthState(signOAuthState(deriveOAuthCookieKey(legacy[0].Bytes()), payload), clk.t)
	assert.True(t, ok)

	// A cookie signed with an unrelated key is rejected.
	_, ok = e.srv.verifyOAuthState(signOAuthState([]byte("not-the-key-not-the-key-not-the!"), payload), clk.t)
	assert.False(t, ok)
}

func TestGitHubOAuth_DisconnectRevoke422KeepsRevoking(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	e.gh.revokeCode = http.StatusUnprocessableEntity
	rec := e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "github_revoke_pending", oauthErrCode(t, rec))
	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusRevoking, row.Status)
	assert.NotEmpty(t, row.AccessTokenEnc)
}

func TestGitHubOAuth_AccountInUseByAnotherUser(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	other := &store.User{ID: tid("oauth-user-b"), Email: "oauth-b@test.dev", DisplayName: "B", Role: store.UserRoleMember}
	createTestUserWithRole(t, e.st, other.ID, other.Email, store.UserRoleMember, store.SystemRoleHubMember)
	rec := e.connect(other)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "github_account_in_use", oauthErrCode(t, rec))
	assert.Zero(t, e.gh.revokes("grant"), "the shared app grant must stay: the first user still holds it")
	assert.Equal(t, 1, e.gh.revokes("token"), "only the new token is revoked")
	assert.Equal(t, store.GitHubOAuthStatusConnected, e.row().Status)

	// Once the first user disconnects, the account is free again.
	require.Equal(t, http.StatusNoContent, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	assert.Equal(t, http.StatusFound, e.connect(other).Code)
}

func TestGitHubOAuth_AccountMismatchDoesNotRevokeOtherUsersGrant(t *testing.T) {
	e := newGHOAuthEnv(t)
	e.gh.profile = githubProfile{ID: 101, Login: "octo"}
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)

	other := &store.User{ID: tid("oauth-user-b"), Email: "oauth-b@test.dev", DisplayName: "B", Role: store.UserRoleMember}
	createTestUserWithRole(t, e.st, other.ID, other.Email, store.UserRoleMember, store.SystemRoleHubMember)
	e.gh.profile = githubProfile{ID: 202, Login: "bob"}
	require.Equal(t, http.StatusFound, e.connect(other).Code)
	otherBefore, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), other.ID)
	require.NoError(t, err)
	otherAccess, err := e.srv.cipher.Decrypt(otherBefore.AccessTokenEnc)
	require.NoError(t, err)

	// User A's callback now resolves to account 202, which User B is connected with.
	grantsBefore, tokensBefore := e.gh.revokes("grant"), e.gh.revokes("token")
	rec := e.connect(e.user)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "github_account_mismatch", oauthErrCode(t, rec))
	assert.Equal(t, grantsBefore, e.gh.revokes("grant"), "a grant revoke would disconnect User B")
	assert.Equal(t, tokensBefore+1, e.gh.revokes("token"), "only the new token is revoked")

	e.gh.mu.Lock()
	revoked := append([]string(nil), e.gh.revoked...)
	e.gh.mu.Unlock()
	assert.NotContains(t, revoked, "token:"+otherAccess, "User B's token must not be revoked")

	otherAfter, err := e.srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), other.ID)
	require.NoError(t, err)
	assert.Equal(t, store.GitHubOAuthStatusConnected, otherAfter.Status)
	assert.EqualValues(t, 202, otherAfter.GitHubUserID)
	assert.Equal(t, otherBefore.AccessTokenEnc, otherAfter.AccessTokenEnc)
}

func TestGitHubOAuth_RotateCommitFailureForcesReauthAndRevokesNewToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	expireAccessToken(t, e)
	cfg, herr := e.srv.githubOAuthReady()
	require.Nil(t, herr)
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{CommitFault: func(int) error { return errors.New("db down") }}
	before := e.row()

	g, _, err := e.srv.rotateLocked(context.Background(), cfg, before, store.GitHubOAuthStatusConnected)
	require.ErrorIs(t, err, ErrGitHubTokenUnavailable)
	assert.Nil(t, g)

	after := e.row()
	assert.Equal(t, store.GitHubOAuthStatusReauthRequired, after.Status)
	assert.Empty(t, after.AccessTokenEnc)
	assert.Empty(t, after.RefreshTokenEnc)
	assert.Equal(t, before.Generation+1, after.Generation)
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	assert.Contains(t, e.gh.revoked, "token:ghu_2", "orphaned refreshed token revoked")
}

func TestGitHubOAuth_SweepBacksOffFailingUser(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	e.gh.revokeCode = http.StatusBadGateway
	require.Equal(t, http.StatusBadGateway, e.do(e.user, http.MethodDelete, "/api/v1/github-oauth", "", nil).Code)
	prevAge := githubOAuthRevokeSweepAge
	githubOAuthRevokeSweepAge = -time.Minute
	t.Cleanup(func() { githubOAuthRevokeSweepAge = prevAge })

	base := e.gh.revokes("grant")
	e.srv.sweepRevokingGitHubOAuth(context.Background())
	assert.Equal(t, base+1, e.gh.revokes("grant"), "first sweep retries")
	e.srv.sweepRevokingGitHubOAuth(context.Background())
	assert.Equal(t, base+1, e.gh.revokes("grant"), "second sweep is inside the backoff window")

	e.srv.githubOAuthSweep.mu.Lock()
	e.srv.githubOAuthSweep.entries[e.user.ID] = githubOAuthSweepEntry{attempts: 1, nextAt: time.Now().Add(-time.Second)}
	e.srv.githubOAuthSweep.mu.Unlock()
	e.srv.sweepRevokingGitHubOAuth(context.Background())
	assert.Equal(t, base+2, e.gh.revokes("grant"), "retried once the backoff elapsed")
}

func TestGitHubOAuth_UnparseableGrantRevokesTokenAndReportsMisconfigured(t *testing.T) {
	e := newGHOAuthEnv(t)
	e.gh.badGrant = true
	rec := e.connect(e.user)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "github_oauth_misconfigured", oauthErrCode(t, rec))
	assert.Equal(t, 1, e.gh.revokes("token"))
	assert.Equal(t, store.GitHubOAuthStatusUnconnected, e.row().Status)
}
