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
	"errors"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// githubOAuthRefreshThreshold is the remaining access-token lifetime below
// which the broker rotates the grant before delivering a ghu_ token.
const githubOAuthRefreshThreshold = 2 * time.Hour

// MetricGitHubOAuthRefresh counts broker refresh attempts by result
// (not_needed, rotated, failed, reauth_required, busy).
const MetricGitHubOAuthRefresh = "scion_hub_github_oauth_refresh_total"

// UserGitHubAccessToken returns a usable ghu_ access token for userID,
// rotating the grant (grant_type=refresh_token) when under
// githubOAuthRefreshThreshold of lifetime remains. Rotation runs under the
// per-user lock (in-process mutex plus the Postgres advisory lock), and the
// rotated pair is persisted before any token is returned, so a crash or
// commit failure after the exchange never delivers a token the Hub cannot
// refresh again: the row is moved to reauth_required instead.
func (s *Server) UserGitHubAccessToken(ctx context.Context, userID string) (string, error) {
	t, err := s.EnsureFreshUserGitHubToken(ctx, userID)
	if err != nil {
		return "", err
	}
	return t.Token, nil
}

// GitIdentity is the git author identity of a connected GitHub account.
type GitIdentity struct {
	Name         string `json:"name"`
	Email        string `json:"email"`
	GitHubLogin  string `json:"github_login"`
	GitHubUserID int64  `json:"github_user_id"`
}

// UserGitHubToken is a delivered ghu_ access token with its grant metadata.
// Token is held in memory only; the refresh token is never exposed.
type UserGitHubToken struct {
	Token      string
	ExpiresAt  time.Time
	Generation int64
	Identity   GitIdentity
	// IssuerAPIBase is the normalized API base of the OAuth instance that
	// issued the grant; the token may only be sent to that instance.
	IssuerAPIBase string
}

func gitIdentityFromRow(row *store.UserGitHubOAuth) GitIdentity {
	name := row.DisplayName
	if name == "" {
		name = row.GitHubLogin
	}
	return GitIdentity{Name: name, Email: row.NoreplyEmail, GitHubLogin: row.GitHubLogin, GitHubUserID: row.GitHubUserID}
}

// EnsureFreshUserGitHubToken returns a usable ghu_ access token for userID
// plus its expiry, the row generation it belongs to and the git identity,
// rotating the grant (grant_type=refresh_token) when under
// githubOAuthRefreshThreshold of lifetime remains. Rotation runs under the
// per-user lock (in-process mutex plus the Postgres advisory lock), and the
// rotated pair is persisted before any token is returned, so a crash or
// commit failure after the exchange never delivers a token the Hub cannot
// refresh again: the row is moved to reauth_required instead.
func (s *Server) EnsureFreshUserGitHubToken(ctx context.Context, userID string) (*UserGitHubToken, error) {
	st := s.githubOAuthStore()
	if st == nil {
		return nil, ErrGitHubOAuthNotConfigured
	}
	var out *UserGitHubToken
	err := s.githubOAuthLocker().withLock(ctx, userID, func(ctx context.Context) error {
		row, err := st.GetUserGitHubOAuth(ctx, userID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return ErrGitHubDisconnected
			}
			return err
		}
		switch row.Status {
		case store.GitHubOAuthStatusReauthRequired:
			return ErrGitHubReauthRequired
		case store.GitHubOAuthStatusConnected:
		default:
			return ErrGitHubDisconnected
		}
		// Config is only needed to deliver or rotate a connected grant, so
		// the persisted cutoff statuses above win over an unreadable secret.
		cfg, herr := s.githubOAuthReady()
		if herr != nil {
			return ErrGitHubOAuthNotConfigured
		}
		// A grant is only valid on the instance that minted it; legacy rows
		// without an issuer and config changes both require a reconnect.
		issuer := normalizeGitHubAPIBase(cfg.APIBase)
		if row.IssuerAPIBase == "" || row.IssuerAPIBase != issuer {
			return ErrGitHubReauthRequired
		}
		if row.AccessTokenEnc == "" || row.AccessTokenExpiresAt == nil {
			return ErrGitHubTokenUnavailable
		}
		now := time.Now()
		current, derr := s.cipher.Decrypt(row.AccessTokenEnc)
		if derr != nil || current == "" {
			return ErrGitHubTokenUnavailable
		}
		if row.AccessTokenExpiresAt.After(now.Add(githubOAuthRefreshThreshold)) {
			oauthMetrics.inc(MetricGitHubOAuthRefresh, "not_needed")
			out = &UserGitHubToken{Token: current, ExpiresAt: *row.AccessTokenExpiresAt, Generation: row.Generation, Identity: gitIdentityFromRow(row), IssuerAPIBase: issuer}
			return nil
		}
		if row.RefreshTokenEnc == "" || row.RefreshTokenExpiresAt == nil || !row.RefreshTokenExpiresAt.After(now) {
			return s.markReauthRequired(ctx, row, "refresh_token_expired")
		}
		g, gen, rerr := s.rotateLocked(ctx, cfg, row, store.GitHubOAuthStatusConnected)
		switch {
		case rerr == nil:
			oauthMetrics.inc(MetricGitHubOAuthRefresh, "rotated")
			out = &UserGitHubToken{Token: g.Access, ExpiresAt: g.AccessExp, Generation: gen, Identity: gitIdentityFromRow(row), IssuerAPIBase: issuer}
			return nil
		case errors.Is(rerr, errBadRefreshToken):
			oauthMetrics.inc(MetricGitHubOAuthRefreshFailure, "bad_refresh_token")
			return s.markReauthRequired(ctx, row, "bad_refresh_token")
		case errors.Is(rerr, ErrGitHubRefreshFailed):
			// Ambiguous: a lost response is indistinguishable from a 5xx that
			// happened before GitHub consumed the refresh token, and a consumed
			// token also revokes the old access token (no grace). So we do not
			// mark reauth_required eagerly (that would burn a healthy grant on
			// every GitHub blip) and never deliver the stored ghu_; the access
			// expiry is still under the threshold, so the next call retries and
			// either rotates or gets bad_refresh_token and moves the row to
			// reauth_required. The failure is counted for alerting.
			oauthMetrics.inc(MetricGitHubOAuthRefreshFailure, "ambiguous")
			oauthMetrics.inc(MetricGitHubOAuthRefresh, "failed")
			return rerr
		default:
			oauthMetrics.inc(MetricGitHubOAuthRefresh, "failed")
			return rerr
		}
	})
	if errors.Is(err, ErrOAuthBusy) {
		oauthMetrics.inc(MetricGitHubOAuthRefresh, "busy")
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// markReauthRequired moves a connected row to reauth_required, wiping its
// tokens. It always returns ErrGitHubReauthRequired unless the write failed.
func (s *Server) markReauthRequired(ctx context.Context, row *store.UserGitHubOAuth, reason string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubOAuthDetachedBudget)
	defer cancel()
	ok, err := s.githubOAuthStore().UpdateUserGitHubOAuth(ctx, row.UserID,
		store.UserGitHubOAuthCond{Generation: row.Generation, Status: store.GitHubOAuthStatusConnected},
		store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusReauthRequired, BumpGeneration: true, WipeTokens: true, StatusReason: &reason, ClearRefreshAttempt: true})
	if err != nil {
		slog.Error("github oauth: could not mark reauth_required", "user_id", row.UserID, "error", err)
		return ErrGitHubTokenUnavailable
	}
	if ok {
		oauthMetrics.inc(MetricGitHubOAuthReauthRequired, "")
		oauthMetrics.inc(MetricGitHubOAuthRefresh, "reauth_required")
	}
	return ErrGitHubReauthRequired
}

// userGitHubAccessTokenPeek reports whether userID has a connected brokered
// grant, without refreshing, locking or calling GitHub, for read-model and
// cache-key paths that must stay bounded and must not trigger a rotation.
// ok is true while the grant can still be refreshed (unexpired refresh
// token); tok is the stored ghu_ only while it is unexpired and is "" once
// it has expired (the mint path rotates it). The token is only ever used for
// a cache key or a bounded live check, never delivered to an agent.
func (s *Server) userGitHubAccessTokenPeek(ctx context.Context, userID string) (tok string, ok bool) {
	st := s.githubOAuthStore()
	if st == nil || !s.githubOAuthCipherReady() {
		return "", false
	}
	row, err := st.GetUserGitHubOAuth(ctx, userID)
	if err != nil || row.Status != store.GitHubOAuthStatusConnected {
		return "", false
	}
	// Same issuer binding as EnsureFreshUserGitHubToken: a grant minted by
	// another instance (or of unknown origin) is never usable here.
	if row.IssuerAPIBase == "" || row.IssuerAPIBase != s.oauthAPIBase() {
		return "", false
	}
	now := time.Now()
	if row.AccessTokenEnc != "" && row.AccessTokenExpiresAt != nil && row.AccessTokenExpiresAt.After(now) {
		if tok, err := s.cipher.Decrypt(row.AccessTokenEnc); err == nil && tok != "" {
			return tok, true
		}
	}
	if row.RefreshTokenEnc != "" && row.RefreshTokenExpiresAt != nil && row.RefreshTokenExpiresAt.After(now) {
		return "", true
	}
	return "", false
}
