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
	"errors"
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
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: row.IssuerAPIBase, AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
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
	failBefore := oauthMetrics.Value(MetricGitHubOAuthRefreshFailure, "ambiguous")

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.ErrorIs(t, err, ErrGitHubRefreshFailed)
	assert.Equal(t, failBefore+1, oauthMetrics.Value(MetricGitHubOAuthRefreshFailure, "ambiguous"))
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
	srv.config.GitHubAppConfig.OAuthAPIBaseURL = srv.config.GitHubAppConfig.APIBaseURL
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
			Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: srv.oauthAPIBase(), AccessEnc: a, RefreshEnc: r, AccessExpiresAt: now.Add(8 * time.Hour), RefreshExpiresAt: now.Add(24 * time.Hour)}})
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

// Cancelling the caller after GitHub has consumed ghr_ must not lose the
// rotated pair: the exchange and commit run detached from the caller's ctx.
func TestUserGitHubAccessToken_CallerCancelMidExchangeStillCommits(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	before := e.row()
	ctx, cancel := context.WithCancel(context.Background())
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{BeforeGitHubCall: func(op string) {
		if op == "refresh" {
			cancel()
		}
	}}

	tok, err := e.srv.UserGitHubAccessToken(ctx, e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, "ghu_2", tok)
	after := e.row()
	assert.Equal(t, before.Generation+1, after.Generation)
	assert.Equal(t, store.GitHubOAuthStatusConnected, after.Status)
}

func TestUserGitHubAccessToken_CancelledBeforeExchangeDoesNotConsumeRefreshToken(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := e.srv.UserGitHubAccessToken(ctx, e.user.ID)
	require.Error(t, err)
	assert.Equal(t, 0, e.gh.refreshes)
	assert.Equal(t, store.GitHubOAuthStatusConnected, e.row().Status)
}

func TestUserGitHubAccessTokenPeek_NeverRotates(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	before := e.row()

	tok, ok := e.srv.userGitHubAccessTokenPeek(context.Background(), e.user.ID)
	assert.True(t, ok)
	assert.Equal(t, "ghu_1", tok)
	assert.Equal(t, 0, e.gh.refreshes)
	assert.Equal(t, before.Generation, e.row().Generation)

	setAccessExpiry(t, e, time.Now().Add(-time.Minute))
	tok, ok = e.srv.userGitHubAccessTokenPeek(context.Background(), e.user.ID)
	assert.True(t, ok, "valid refresh token still counts as identity")
	assert.Empty(t, tok, "expired token is not returned")
	assert.Equal(t, 0, e.gh.refreshes)
}

func TestUserGitHubAccessTokenPeek_RequiresGrantIssuer(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	_, ok := e.srv.userGitHubAccessTokenPeek(context.Background(), e.user.ID)
	require.True(t, ok)

	const ghes = "https://ghes.example.com/api/v3"
	e.srv.config.GitHubAppConfig.OAuthAPIBaseURL = ghes
	e.srv.config.GitHubAppConfig.APIBaseURL = ghes
	tok, ok := e.srv.userGitHubAccessTokenPeek(context.Background(), e.user.ID)
	assert.False(t, ok, "grant from another instance is not peekable")
	assert.Empty(t, tok)
}

func TestGitHubAssociation_StoredPATTakesPrecedenceOverGHU(t *testing.T) {
	srv, st := testServer(t)
	erinID := tid("erin")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5603, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, erinID, "ghu_erin")
	giveUserGitHubToken(t, srv, st, erinID, "ghp_erin")
	gh.grant("ghp_erin", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})

	p := createAssocProject(t, st, "assoc-pat-first", gh.remote("acme", "widgets"), erinID, ptrInt64(5603))
	token, _, err := srv.MintGitHubAppTokenForProject(context.Background(), p)
	require.NoError(t, err)
	assert.NotEmpty(t, token)
}

func TestGitHubAssociation_NonCreatorGHUNeverConsulted(t *testing.T) {
	srv, st := testServer(t)
	frankID, creatorID := tid("frank"), tid("creator-no-token")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5604, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, frankID, "ghu_frank")
	gh.grant("ghu_frank", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})
	createTestUserWithRole(t, st, creatorID, "creator@test.dev", store.UserRoleMember, store.SystemRoleHubMember)

	p := createAssocProject(t, st, "assoc-non-creator", gh.remote("acme", "widgets"), creatorID, ptrInt64(5604))
	token, _, err := srv.MintGitHubAppTokenForProject(context.Background(), p)
	require.ErrorIs(t, err, errGitHubAssociationUnauthorized)
	assert.Empty(t, token)
}

func TestGitHubAssociation_BrokerBusyIsInconclusiveNotUnauthorized(t *testing.T) {
	srv, st := testServer(t)
	graceID := tid("grace")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5605, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, graceID, "ghu_grace")
	gh.grant("ghu_grace", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})
	locker := srv.githubOAuthLocker()
	locker.wait = 20 * time.Millisecond

	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = locker.withLock(context.Background(), graceID, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	p := createAssocProject(t, st, "assoc-busy", gh.remote("acme", "widgets"), graceID, ptrInt64(5605))
	token, _, err := srv.MintGitHubAppTokenForProject(context.Background(), p)
	require.Error(t, err)
	assert.Empty(t, token)
	assert.NotErrorIs(t, err, errGitHubAssociationUnauthorized)
	assert.ErrorIs(t, err, errGitHubAssociationCheckFailed)
}

// A ghu_ minted by one GitHub instance must never be sent to another.
func TestGitHubAssociation_GHUNotForwardedToDifferentInstance(t *testing.T) {
	srv, st := testServer(t)
	hankID := tid("hank")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5606, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, hankID, "ghu_hank")
	gh.grant("ghu_hank", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})
	srv.mu.Lock()
	srv.config.GitHubAppConfig.OAuthAPIBaseURL = "https://api.github.com"
	srv.mu.Unlock()

	p := createAssocProject(t, st, "assoc-ghu-mismatch", gh.remote("acme", "widgets"), hankID, ptrInt64(5606))
	token, _, err := srv.MintGitHubAppTokenForProject(context.Background(), p)
	require.ErrorIs(t, err, errGitHubAssociationUnauthorized)
	assert.Empty(t, token)
	_, ok := srv.userGitHubAccessTokenPeek(context.Background(), hankID)
	assert.False(t, ok, "grant issued by another instance is not usable")
	tok, has, err := srv.peekCreatorGitHubToken(context.Background(), p)
	require.NoError(t, err)
	assert.False(t, has)
	assert.Empty(t, tok)
}

// Read-model authorization must never rotate, even near expiry.
func TestGitHubAssociation_ReadModelNeverRotatesNearExpiry(t *testing.T) {
	srv, st := testServer(t)
	ivyID := tid("ivy")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5607, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, ivyID, "ghu_ivy")
	gh.grant("ghu_ivy", "acme/widgets", githubapp.RepoAccess{Push: true, Pull: true})
	fake := newFakeOAuthGitHub()
	srv.githubOAuthClient = &http.Client{Transport: fake}
	row, err := srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), ivyID)
	require.NoError(t, err)
	ok, err := srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), ivyID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: row.IssuerAPIBase, AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
			AccessExpiresAt: time.Now().Add(time.Hour), RefreshExpiresAt: time.Now().Add(24 * time.Hour)}})
	require.NoError(t, err)
	require.True(t, ok)

	p := createAssocProject(t, st, "assoc-readmodel", gh.remote("acme", "widgets"), ivyID, ptrInt64(5607))
	_, _ = srv.authorizeGitHubAppAssociation(withNoBrokerRotation(context.Background()), p, 5607)
	assert.Equal(t, 0, fake.refreshes)
	after, err := srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), ivyID)
	require.NoError(t, err)
	assert.Equal(t, row.Generation, after.Generation)
}

// A commit that landed but whose acknowledgement was lost must be reconciled,
// not revoked and abandoned.
func TestUserGitHubAccessToken_LostCommitAckReconciles(t *testing.T) {
	e := newGHOAuthEnv(t)
	require.Equal(t, http.StatusFound, e.connect(e.user).Code)
	setAccessExpiry(t, e, time.Now().Add(time.Hour))
	before := e.row()
	e.srv.githubOAuthTestHooks = &githubOAuthHooks{LostCommitAck: func(attempt int) error {
		if attempt == 0 {
			return errors.New("connection reset")
		}
		return nil
	}}

	tok, err := e.srv.UserGitHubAccessToken(context.Background(), e.user.ID)
	require.NoError(t, err)
	assert.Equal(t, "ghu_2", tok)
	after := e.row()
	assert.Equal(t, before.Generation+1, after.Generation)
	assert.Equal(t, store.GitHubOAuthStatusConnected, after.Status)
	assert.Empty(t, e.gh.revoked)
}

// An expired ghu_ with a valid ghr_ is unverified for the read model: never a
// GitHub check, never a cached denial, and trigger authoring still accepts.
func TestGitHubAssociation_ExpiredGHUValidGHRIsUnverifiedNotDenied(t *testing.T) {
	srv, st := testServer(t)
	jackID := tid("jack")
	gh := newFakeGitHubForAssoc(t)
	configureFakeGitHubApp(t, srv, gh)
	createAssocInstallation(t, st, 5608, "acme", "acme/widgets")
	seedConnectedGHU(t, srv, st, jackID, "ghu_jack")
	row, err := srv.githubOAuthStore().GetUserGitHubOAuth(context.Background(), jackID)
	require.NoError(t, err)
	ok, err := srv.githubOAuthStore().UpdateUserGitHubOAuth(context.Background(), jackID, store.UserGitHubOAuthCond{Generation: row.Generation},
		store.UserGitHubOAuthPatch{Tokens: &store.UserGitHubOAuthTokens{IssuerAPIBase: row.IssuerAPIBase, AccessEnc: row.AccessTokenEnc, RefreshEnc: row.RefreshTokenEnc,
			AccessExpiresAt: time.Now().Add(-time.Minute), RefreshExpiresAt: time.Now().Add(24 * time.Hour)}})
	require.NoError(t, err)
	require.True(t, ok)
	p := createAssocProject(t, st, "assoc-expired-ghu", gh.remote("acme", "widgets"), jackID, ptrInt64(5608))

	tok, has, err := srv.peekCreatorGitHubToken(context.Background(), p)
	require.NoError(t, err)
	assert.True(t, has)
	assert.Empty(t, tok)

	_, err = srv.authorizeGitHubAppAssociation(withNoBrokerRotation(context.Background()), p, 5608)
	require.ErrorIs(t, err, errGitHubAssociationCheckFailed)
	require.NotErrorIs(t, err, errGitHubAssociationUnauthorized)
	repoCalls, _ := gh.counts()
	assert.Equal(t, 0, repoCalls)

	authorized, err := srv.hasAuthorizedGitHubAssociationCached(context.Background(), p)
	require.NoError(t, err)
	assert.True(t, authorized)
}
