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
	cfg, herr := s.githubOAuthReady()
	if herr != nil {
		return "", ErrGitHubOAuthNotConfigured
	}
	st := s.githubOAuthStore()
	var access string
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
			access = current
			return nil
		}
		if row.RefreshTokenEnc == "" || row.RefreshTokenExpiresAt == nil || !row.RefreshTokenExpiresAt.After(now) {
			return s.markReauthRequired(ctx, row, "refresh_token_expired")
		}
		g, _, rerr := s.rotateLocked(ctx, cfg, row, store.GitHubOAuthStatusConnected)
		switch {
		case rerr == nil:
			oauthMetrics.inc(MetricGitHubOAuthRefresh, "rotated")
			access = g.Access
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
		return "", err
	}
	return access, nil
}

// markReauthRequired moves a connected row to reauth_required, wiping its
// tokens. It always returns ErrGitHubReauthRequired unless the write failed.
func (s *Server) markReauthRequired(ctx context.Context, row *store.UserGitHubOAuth, reason string) error {
	ok, err := s.githubOAuthStore().UpdateUserGitHubOAuth(context.WithoutCancel(ctx), row.UserID,
		store.UserGitHubOAuthCond{Generation: row.Generation, Status: store.GitHubOAuthStatusConnected},
		store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusReauthRequired, BumpGeneration: true, WipeTokens: true, StatusReason: &reason, ClearRefreshAttempt: true})
	if err != nil {
		slog.Error("github oauth: could not mark reauth_required", "user_id", row.UserID, "error", err)
		return ErrGitHubTokenUnavailable
	}
	if ok {
		oauthMetrics.inc(MetricGitHubOAuthReauthRequired, "")
	}
	return ErrGitHubReauthRequired
}

// userGitHubAccessTokenPeek returns the user's stored ghu_ without ever
// refreshing, locking or calling GitHub, for read-model and cache-key paths
// that must stay bounded and must not trigger a rotation. It returns the
// token while it has not expired (the mint path may rotate it sooner, which
// only changes the cache key) and ("", false) otherwise. The value is never
// delivered to an agent.
func (s *Server) userGitHubAccessTokenPeek(ctx context.Context, userID string) (string, bool) {
	st := s.githubOAuthStore()
	if st == nil || !s.githubOAuthCipherReady() {
		return "", false
	}
	row, err := st.GetUserGitHubOAuth(ctx, userID)
	if err != nil || row.Status != store.GitHubOAuthStatusConnected || row.AccessTokenEnc == "" ||
		row.AccessTokenExpiresAt == nil || !row.AccessTokenExpiresAt.After(time.Now()) {
		return "", false
	}
	tok, err := s.cipher.Decrypt(row.AccessTokenEnc)
	if err != nil || tok == "" {
		return "", false
	}
	return tok, true
}
