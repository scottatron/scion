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
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// setAccessExpiry rewrites the stored access-token expiry, keeping tokens.
func setAccessExpiry(t *testing.T, e *ghOAuthEnv, exp time.Time) {
	t.Helper()
	row := e.row()
	ok, err := e.srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), e.user.ID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
			AccessExpiresAt: exp, RefreshExpiresAt: time.Now().Add(30 * 24 * time.Hour)}})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestUserGitHubAccessToken_FreshTokenNotRefreshed(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	before := e.row()

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, "ghu_1", tok)
	assert.Equal(t, 0, e.gh.refreshes)
	assert.Equal(t, before.Generation, e.row().Generation)
}

func TestUserGitHubAccessToken_RotatesUnderTwoHoursAndPersistsFirst(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	before := e.row()

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, "ghu_2", tok)
	assert.Equal(t, 1, e.gh.refreshes)

	after := e.row()
	assert.Equal(t, before.Generation+1, after.Generation)
	stored, err := e.srv.cipher.Decrypt(after.AccessTokenEnc)
	require.NoError(t, err)
	assert.Equal(t, tok, stored, "returned token is the persisted one")
	assert.True(t, after.AccessTokenExpiresAt.After(time.Now().Add(githubOAuthRefreshThreshold)))
}

func TestUserGitHubAccessToken_ConcurrentCallersRotateOnce(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))

	const n = 8
	toks := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
			assert.NoError(t, err)
			toks[i] = tok
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, e.gh.refreshes, "one refresh per user for all callers")
	for _, tok := range toks {
		assert.Equal(t, "ghu_2", tok)
	}
}

func TestUserGitHubAccessToken_BadRefreshTokenRequiresReauth(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	e.gh.refreshErr = "bad_refresh_token"
	reauthBefore := oauthMetrics.Value(MetricGitHubOAuthReauthRequired, "")

	_, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubReauthRequired)
	row := e.row()
	assert.Equal(t, store.GitHubOAuthStatusReauthRequired, row.Status)
	assert.Empty(t, row.AccessTokenEnc)
	assert.Equal(t, reauthBefore+1, oauthMetrics.Value(MetricGitHubOAuthReauthRequired, ""))

	_, err = e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubReauthRequired)
	assert.Equal(t, 1, e.gh.refreshes, "no further exchange once reauth_required")
}

func TestUserGitHubAccessToken_CommitFailureNeverDeliversToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{CommitFault: func(int) error { return context.DeadlineExceeded }}

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.Error(t, err)
	assert.Empty(t, tok)
	assert.Equal(t, store.GitHubOAuthStatusReauthRequired, e.row().Status)
}

// A lost refresh response may have consumed ghr_1 and revoked ghu_1, so the
// stored ghu_ is never delivered; the retry then lands in reauth_required.
func TestUserGitHubAccessToken_AmbiguousRefreshFailureNeverDeliversStoredToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	e.gh.tokenCode = http.StatusBadGateway

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubRefreshFailed)
	assert.Empty(t, tok)
	assert.Equal(t, store.GitHubOAuthStatusConnected, e.row().Status)

	e.gh.mu.Lock()
	e.gh.tokenCode = 0
	e.gh.refreshErr = "bad_refresh_token"
	e.gh.mu.Unlock()
	_, err = e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubReauthRequired)
	assert.Equal(t, store.GitHubOAuthStatusReauthRequired, e.row().Status)
}

// seedConnectedGHU stores a connected grant for userID holding access token ghu.
func seedConnectedGHU(t *testing.T, srv *Server, st store.Store, userID, ghu string) {
	t.Helper()
	ctx := context.Background()
	secretPath := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secretPath, []byte("client-secret-value\n"), 0o600))
	srv.cipher = ciphertest.Legacy()
	srv.mu.Lock()
	srv.config.GitHubAppConfig.OAuthClientID = "Iv1.test"
	srv.config.GitHubAppConfig.OAuthClientSecretPath = secretPath
	srv.mu.Unlock()
	srv.githubOAuthClient = &http.Client{Transport: newFakeOAuthGitHub()}
	createTestUserWithRole(t, st, userID, userID+"@test.dev", store.UserRoleMember, store.SystemRoleHubMember)
	os_, ok := st.(store.UserGitHubOAuthStore)
	require.True(t, ok)
	row, err := os_.EnsureUserGitHubOAuth(ctx, userID)
	require.NoError(t, err)
	a, err := srv.cipher.Encrypt(ghu)
	require.NoError(t, err)
	r, err := srv.cipher.Encrypt("ghr_seed")
	require.NoError(t, err)
	now := time.Now()
	updated, err := os_.UpdateUserGitHubOAuth(ctx, userID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusConnected, BumpGeneration: true, ConnectedAt: &now,
			Tokens: &store.UserGitHubOAuthTokens{AccessEnc: a, RefreshEnc: r, AccessExpiresAt: now.Add(8 * time.Hour), RefreshExpiresAt: now.Add(24 * time.Hour)}})
	require.NoError(t, err)
	require.True(t, updated)
}

func TestGitHubAssociation_CreatorGHUFallbackProof(t *testing.T) {
	cases := []struct {
		name      string
		access    *githubapp.RepoAccess
		wantRepo  bool
		wantWrite bool
	}{
		{"push", &githubapp.RepoAccess{Push: true, Pull: true}, true, true},
		{"pull_only", &githubapp.RepoAccess{Pull: true}, true, false},
		{"denied", nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			carolID := tid("carol")
			srv, st := testServer(t)
			ctx := context.Background()
			gh := newFakeGitHubForAssoc(t)
			configureFakeGitHubApp(t, srv, gh)
			createAssocInstallation(t, st, 5601, "acme", "acme/widgets")
			seedConnectedGHU(t, srv, st, carolID, "ghu_carol")
			if tc.access != nil {
				gh.grant("ghu_carol", "acme/widgets", *tc.access)
			}

			p := createAssocProject(t, st, "assoc-ghu-"+tc.name, gh.remote("acme", "widgets"), carolID, ptrInt64(5601))
			token, _, err := srv.MintGitHubAppTokenForProject(ctx, p)
			if !tc.wantRepo {
				require.Error(t, err)
				assert.Empty(t, token)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, token)
			_, mints := gh.counts()
			require.Len(t, mints, 1)
			for name, level := range mints[0].Permissions {
				if !tc.wantWrite {
					assert.Equal(t, "read", level, "permission %s", name)
				}
			}
		})
	}
}

func TestGitHubAssociation_CreatorNotConnectedNoGHUProof(t *testing.T) {
	daveID := tid("dave")
	srv, st := testServer(t)
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5602, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, daveID, "ghu_dave")
	gh.grant("ghu_dave", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})
	row, err := srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), daveID)
	require.NoError(t, err)
	ok, err := srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), daveID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusReauthRequired, WipeTokens: true, BumpGeneration: true})
	require.NoError(t, err)
	require.True(t, ok)

	p := createAssocProject(t, st, "assoc-ghu-reauth", gh.remote("acme", "widgets"), daveID, ptrInt64(5602))
	token, _, err := srv.MintGitHubAppTokenForProject(context.Background(), p)
	require.Error(t, err)
	assert.Empty(t, token)
}
