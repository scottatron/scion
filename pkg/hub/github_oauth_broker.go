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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Per-user GitHub App OAuth broker (docs/specs/github-oauth-broker-contract.md).
// ghr_ never leaves this file's callers' process: no function here returns it
// to an HTTP response, log line or error string.

// Typed broker errors (errors.Is).
var (
	ErrGitHubDisconnected       = errors.New("github oauth: disconnected")
	ErrGitHubReauthRequired     = errors.New("github oauth: reauthorization required")
	ErrGitHubOAuthBusy          = ErrOAuthBusy
	ErrGitHubRefreshFailed      = errors.New("github oauth: refresh failed")
	ErrGitHubTokenUnavailable   = errors.New("github oauth: token unavailable")
	ErrGitHubOAuthNotConfigured = errors.New("github oauth: not configured")
	ErrGitHubOAuthMisconfigured = errors.New("github oauth: misconfigured")

	errGitHubTransient      = errors.New("github oauth: transient failure")
	errGitHubRevokeRejected = errors.New("github oauth: revoke rejected")
	errBadRefreshToken      = errors.New("github oauth: bad_refresh_token")
)

const (
	githubOAuthCallTimeout       = 10 * time.Second
	githubOAuthDefaultRefreshTTL = 15897600 * time.Second
	// githubOAuthDetachedBudget bounds work that must survive caller
	// cancellation (post-exchange persist, revoke, reauth write): the exchange
	// call timeout, the revoke call timeout, and slack for the commit retries.
	githubOAuthDetachedBudget = 3 * githubOAuthCallTimeout
)

// githubOAuthRevokeSweepAge is how long a row must sit in revoking before the
// sweep retries it (variable so tests can shorten it).
var githubOAuthRevokeSweepAge = 30 * time.Second

// githubOAuthCommitRetryDelays bound the post-exchange commit retries
// (contract §3.4 step 8). Variable so tests can run quickly.
var githubOAuthCommitRetryDelays = []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 450 * time.Millisecond}

// githubOAuthHooks lets tests observe/inject faults at contract-defined points.
type githubOAuthHooks struct {
	// BeforeGitHubCall runs before every outbound GitHub call with an op name
	// ("exchange", "user", "refresh", "revoke_grant", "revoke_token").
	BeforeGitHubCall func(op string)
	// CommitFault, when non-nil, is consulted before each rotation commit
	// attempt (attempt starts at 0); a non-nil error aborts that attempt.
	CommitFault func(attempt int) error
	// LostCommitAck, when non-nil, runs after a rotation commit was applied;
	// a non-nil error simulates the acknowledgement being lost.
	LostCommitAck func(attempt int) error
}

// githubOAuthSettings is the resolved OAuth client configuration.
type githubOAuthSettings struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	APIBase      string
	WebBase      string
}

// githubOAuthHTTPError is a wire-level failure rendered by the handlers.
type githubOAuthHTTPError struct {
	Status     int
	Code       string
	Message    string
	Details    map[string]interface{}
	RetryAfter bool
}

func (e *githubOAuthHTTPError) Error() string { return e.Code }

func oauthErr(status int, code, msg string) *githubOAuthHTTPError {
	return &githubOAuthHTTPError{Status: status, Code: code, Message: msg}
}

// oauthGrant is a plaintext token pair, in memory only.
type oauthGrant struct {
	Access     string
	Refresh    string
	AccessExp  time.Time
	RefreshExp time.Time
}

type githubOAuthAPIError struct{ Code string }

func (e *githubOAuthAPIError) Error() string { return "github oauth error: " + e.Code }

func (s *Server) githubOAuthStore() store.UserGitHubOAuthStore {
	st, _ := s.store.(store.UserGitHubOAuthStore)
	return st
}

func (s *Server) githubOAuthLocker() *userOAuthLocker {
	s.githubOAuthOnce.Do(func() { s.githubOAuthLock = newUserOAuthLocker(s.store, s.config.DatabaseMaxOpenConns) })
	return s.githubOAuthLock
}

func (s *Server) oauthBeforeCall(op string) {
	if h := s.githubOAuthTestHooks; h != nil && h.BeforeGitHubCall != nil {
		h.BeforeGitHubCall(op)
	}
}

// githubOAuthWebBase maps an API base to the OAuth web base.
func githubOAuthWebBase(apiBase string) string {
	b := strings.TrimRight(apiBase, "/")
	if b == "https://api.github.com" {
		return "https://github.com"
	}
	return strings.TrimSuffix(b, "/api/v3")
}

// githubOAuthSettings resolves configuration. ok is false unless the client
// id, client secret and App id are all set (contract §5.0) and the Hub cipher
// can seal tokens (never stored in plaintext).
func (s *Server) resolveGitHubOAuthSettings() (githubOAuthSettings, bool) {
	s.mu.RLock()
	cfg := s.config.GitHubAppConfig
	s.mu.RUnlock()
	if cfg.OAuthClientID == "" || cfg.OAuthClientSecretPath == "" || cfg.AppID == 0 {
		return githubOAuthSettings{}, false
	}
	raw, err := os.ReadFile(cfg.OAuthClientSecretPath)
	secret := strings.TrimSpace(string(raw))
	if err != nil || secret == "" {
		return githubOAuthSettings{}, false
	}
	out := githubOAuthSettings{ClientID: cfg.OAuthClientID, ClientSecret: secret, RedirectURL: cfg.OAuthRedirectURL, APIBase: cfg.OAuthAPIBaseURL}
	if out.APIBase == "" {
		out.APIBase = "https://api.github.com"
	}
	out.APIBase = strings.TrimRight(out.APIBase, "/")
	out.WebBase = githubOAuthWebBase(out.APIBase)
	if out.RedirectURL == "" {
		out.RedirectURL = strings.TrimRight(s.HubEndpointFor(HubEndpointForInviteLinks), "/") + "/api/v1/github-oauth/callback"
	}
	return out, true
}

// githubOAuthCipherReady reports whether tokens can be sealed.
func (s *Server) githubOAuthCipherReady() bool { return s.cipher != nil && s.cipher.Enabled() }

func (s *Server) githubOAuthReady() (githubOAuthSettings, *githubOAuthHTTPError) {
	cfg, ok := s.resolveGitHubOAuthSettings()
	if !ok || s.githubOAuthStore() == nil || !s.githubOAuthCipherReady() {
		return cfg, oauthErr(http.StatusServiceUnavailable, "github_oauth_not_configured", "GitHub OAuth is not configured")
	}
	return cfg, nil
}

func (s *Server) githubOAuthHTTP() *http.Client {
	if s.githubOAuthClient != nil {
		return s.githubOAuthClient
	}
	return &http.Client{Timeout: githubOAuthCallTimeout}
}

func (s *Server) oauthDo(ctx context.Context, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, githubOAuthCallTimeout)
	// The response body is fully read by callers before cancel fires via
	// the wrapper below.
	resp, err := s.githubOAuthHTTP().Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseBody) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

type githubTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_token_expires_in"`
	Error            string `json:"error"`
}

// tokenRequest posts to the OAuth token endpoint. GitHub reports OAuth errors
// as HTTP 200 + {"error":...}; those return *githubOAuthAPIError. Transport
// errors, 5xx and unparsable bodies return errGitHubTransient.
func (s *Server) tokenRequest(ctx context.Context, cfg githubOAuthSettings, op string, form url.Values) (*githubTokenResponse, error) {
	s.oauthBeforeCall(op)
	form.Set("client_id", cfg.ClientID)
	form.Set("client_secret", cfg.ClientSecret)
	req, err := http.NewRequest(http.MethodPost, cfg.WebBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, errGitHubTransient
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.oauthDo(ctx, req)
	if err != nil {
		return nil, errGitHubTransient
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode >= 500 {
		return nil, errGitHubTransient
	}
	var out githubTokenResponse
	if json.Unmarshal(body, &out) != nil {
		return nil, errGitHubTransient
	}
	if out.Error != "" {
		return nil, &githubOAuthAPIError{Code: out.Error}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errGitHubTransient
	}
	return &out, nil
}

// parseGrant validates a token response and converts it to a grant.
func parseGrant(r *githubTokenResponse, now time.Time) (*oauthGrant, error) {
	if !strings.HasPrefix(r.AccessToken, "ghu_") || !strings.HasPrefix(r.RefreshToken, "ghr_") || r.ExpiresIn <= 0 {
		return nil, errGitHubTransient
	}
	g := &oauthGrant{Access: r.AccessToken, Refresh: r.RefreshToken, AccessExp: now.Add(time.Duration(r.ExpiresIn) * time.Second)}
	g.RefreshExp = now.Add(githubOAuthDefaultRefreshTTL)
	if r.RefreshExpiresIn > 0 {
		g.RefreshExp = now.Add(time.Duration(r.RefreshExpiresIn) * time.Second)
	}
	return g, nil
}

type githubProfile struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
}

func (s *Server) fetchGitHubProfile(ctx context.Context, cfg githubOAuthSettings, access string) (*githubProfile, error) {
	s.oauthBeforeCall("user")
	req, err := http.NewRequest(http.MethodGet, cfg.APIBase+"/user", nil)
	if err != nil {
		return nil, errGitHubTransient
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.oauthDo(ctx, req)
	if err != nil {
		return nil, errGitHubTransient
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var p githubProfile
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, &p) != nil || p.ID <= 0 || p.Login == "" {
		return nil, errGitHubTransient
	}
	return &p, nil
}

func noreplyEmail(p *githubProfile) string {
	return fmt.Sprintf("%d+%s@users.noreply.github.com", p.ID, p.Login)
}

// revokeAtGitHub calls DELETE /applications/{client_id}/{grant|token}. nil
// means the token/grant is gone (204/404); errGitHubTransient for
// network/5xx; errGitHubRevokeRejected for any other 4xx, including 401, which
// means the application's client credentials were rejected and says nothing
// about the grant.
func (s *Server) revokeAtGitHub(ctx context.Context, cfg githubOAuthSettings, kind, access string) error {
	s.oauthBeforeCall("revoke_" + kind)
	payload, _ := json.Marshal(map[string]string{"access_token": access})
	req, err := http.NewRequest(http.MethodDelete, cfg.APIBase+"/applications/"+url.PathEscape(cfg.ClientID)+"/"+kind, bytes.NewReader(payload))
	if err != nil {
		return errGitHubTransient
	}
	req.SetBasicAuth(cfg.ClientID, cfg.ClientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.oauthDo(ctx, req)
	if err != nil {
		return errGitHubTransient
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusNoContent, resp.StatusCode == http.StatusNotFound:
		return nil
	case resp.StatusCode >= 500:
		return errGitHubTransient
	default:
		return errGitHubRevokeRejected
	}
}

// sealGrant seals g and stamps it with the issuer of cfg, the config that
// minted it, so the tokens and their issuer are always written together.
func (s *Server) sealGrant(cfg githubOAuthSettings, g *oauthGrant) (*store.UserGitHubOAuthTokens, error) {
	a, err := s.cipher.Encrypt(g.Access)
	if err != nil {
		return nil, err
	}
	r, err := s.cipher.Encrypt(g.Refresh)
	if err != nil {
		return nil, err
	}
	return &store.UserGitHubOAuthTokens{IssuerAPIBase: normalizeGitHubAPIBase(cfg.APIBase), AccessEnc: a, RefreshEnc: r, AccessExpiresAt: g.AccessExp, RefreshExpiresAt: g.RefreshExp}, nil
}

// countLiveUserModeAgents counts the user's agents (including --allow-progeny
// descendants) with preference "user" that are not stopped, errored or
// deleted. Paused github_auth_required agents count as live.
func (s *Server) countLiveUserModeAgents(ctx context.Context, userID string) (int, error) {
	seen := map[string]bool{}
	for _, f := range []store.AgentFilter{{AncestorID: userID}, {CreatedBy: userID}} {
		cursor := ""
		for {
			res, err := s.store.ListAgents(ctx, f, store.ListOptions{Limit: 200, Cursor: cursor, SkipTotalCount: true})
			if err != nil {
				return 0, err
			}
			for i := range res.Items {
				a := &res.Items[i]
				if resolveOriginUserID(a) != userID || !usesUserOAuthGitHubToken(a) {
					continue
				}
				if p := a.Phase; p == "stopped" || p == "error" {
					continue
				}
				seen[a.ID] = true
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}
	return len(seen), nil
}

// connectGitHubOAuth runs the whole callback exchange-and-persist step under
// the per-user lock (contract §6.2 step 5), so the code exchange cannot
// interleave with a disconnect's grant revocation: a token minted here is
// either committed before the disconnect starts or never minted while it is
// pending. Every failure after the exchange revokes the new token.
func (s *Server) connectGitHubOAuth(ctx context.Context, cfg githubOAuthSettings, userID, code, verifier string) *githubOAuthHTTPError {
	st := s.githubOAuthStore()
	var g *oauthGrant
	var oldAccess string
	err := s.githubOAuthLocker().withLock(ctx, userID, func(ctx context.Context) error {
		row, err := st.EnsureUserGitHubOAuth(ctx, userID)
		if err != nil {
			return err
		}
		if row.Status == store.GitHubOAuthStatusRevoking {
			return oauthErr(http.StatusConflict, "github_disconnect_pending", "a GitHub disconnect is still being completed")
		}
		resp, err := s.tokenRequest(ctx, cfg, "exchange", url.Values{"code": {code}, "redirect_uri": {cfg.RedirectURL}, "code_verifier": {verifier}})
		if err != nil {
			var ae *githubOAuthAPIError
			if errors.As(err, &ae) && ae.Code == "bad_verification_code" {
				return oauthErr(http.StatusBadRequest, "invalid_grant", "the authorization code is invalid or expired")
			}
			return oauthErr(http.StatusBadGateway, "github_exchange_failed", "GitHub token exchange failed")
		}
		g, err = parseGrant(resp, time.Now())
		if err != nil {
			g = nil
			s.bestEffortRevoke(ctx, cfg, "token", resp.AccessToken)
			return oauthErr(http.StatusBadGateway, "github_oauth_misconfigured", "GitHub returned an unexpected token response; check the GitHub App token settings")
		}
		prof, err := s.fetchGitHubProfile(ctx, cfg, g.Access)
		if err != nil {
			return oauthErr(http.StatusBadGateway, "github_profile_failed", "failed to read the GitHub profile")
		}
		if row.GitHubUserID != 0 && row.GitHubUserID != prof.ID {
			blocker, running := "", 0
			if row.Status != store.GitHubOAuthStatusUnconnected {
				blocker = "linked_account"
			} else {
				n, err := s.countLiveUserModeAgents(ctx, userID)
				if err != nil {
					return err
				}
				if n > 0 {
					blocker, running = "running_agents", n
				}
			}
			if blocker != "" {
				// Revoke only the freshly exchanged token (see the error path below): a grant
				// revoke would end the GitHub account's app grant for any other Scion user on it.
				e := oauthErr(http.StatusConflict, "github_account_mismatch", "this GitHub account differs from the account already linked")
				e.Details = map[string]interface{}{"linked_login": row.GitHubLogin, "attempted_login": prof.Login, "blocker": blocker, "running_agents": running}
				return e
			}
		}
		if row.Status == store.GitHubOAuthStatusConnected && row.AccessTokenEnc != "" {
			if plain, derr := s.cipher.Decrypt(row.AccessTokenEnc); derr == nil {
				oldAccess = plain
			}
		}
		sealed, err := s.sealGrant(cfg, g)
		if err != nil {
			return oauthErr(http.StatusServiceUnavailable, "github_oauth_not_configured", "GitHub OAuth is not configured")
		}
		now := time.Now()
		ok, err := st.UpdateUserGitHubOAuth(ctx, userID, store.UserGitHubOAuthCond{Generation: row.Generation}, store.UserGitHubOAuthPatch{
			Status: store.GitHubOAuthStatusConnected, BumpGeneration: true, ClearReason: true,
			Identity: &store.UserGitHubOAuthIdentity{GitHubUserID: prof.ID, Login: prof.Login, DisplayName: firstNonEmpty(prof.Name, prof.Login), NoreplyEmail: noreplyEmail(prof)},
			Tokens:   sealed, ConnectedAt: &now, ClearRefreshAttempt: true,
		})
		if errors.Is(err, store.ErrGitHubAccountInUse) {
			e := oauthErr(http.StatusConflict, "github_account_in_use", "this GitHub account is already linked to another user")
			e.Details = map[string]interface{}{"attempted_login": prof.Login}
			return e
		}
		if err != nil {
			return err
		}
		if !ok {
			return ErrOAuthBusy
		}
		return nil
	})
	if err != nil {
		var he *githubOAuthHTTPError
		oauthMetrics.inc(MetricGitHubOAuthConnect, connectResultLabel(err))
		if g != nil {
			s.bestEffortRevoke(ctx, cfg, "token", g.Access)
		}
		switch {
		case errors.As(err, &he):
			return he
		case errors.Is(err, ErrOAuthBusy):
			e := oauthErr(http.StatusServiceUnavailable, "github_oauth_busy", "GitHub OAuth is busy, retry shortly")
			e.RetryAfter = true
			return e
		default:
			slog.Error("github oauth connect persist failed", "user_id", userID, "error", err)
			return oauthErr(http.StatusInternalServerError, ErrCodeInternalError, "failed to save GitHub connection")
		}
	}
	oauthMetrics.inc(MetricGitHubOAuthConnect, "success")
	if oldAccess != "" {
		s.bestEffortRevoke(ctx, cfg, "token", oldAccess)
	}
	return nil
}

func connectResultLabel(err error) string {
	var he *githubOAuthHTTPError
	switch {
	case errors.As(err, &he) && he.Code == "github_account_mismatch":
		return "account_mismatch"
	case errors.As(err, &he) && he.Code == "github_disconnect_pending":
		return "disconnect_pending"
	case errors.Is(err, ErrOAuthBusy):
		return "busy"
	}
	return "error"
}

func (s *Server) bestEffortRevoke(ctx context.Context, cfg githubOAuthSettings, kind, access string) {
	if err := s.revokeAtGitHub(context.WithoutCancel(ctx), cfg, kind, access); err != nil {
		slog.Warn("github oauth best-effort revoke failed", "kind", kind, "error", err)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// rotateLocked performs contract §3.4 steps 5-8 for a row the caller holds
// the lock for. guardStatus is the status the commit CAS requires. On success
// it returns the new plaintext grant and generation, persisted. It never
// returns tokens when the commit failed.
func (s *Server) rotateLocked(ctx context.Context, cfg githubOAuthSettings, row *store.UserGitHubOAuth, guardStatus string) (*oauthGrant, int64, error) {
	st := s.githubOAuthStore()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	base := ctx
	now := time.Now()
	refresh, err := s.cipher.Decrypt(row.RefreshTokenEnc)
	if err != nil || refresh == "" {
		return nil, 0, ErrGitHubTokenUnavailable
	}
	// The attempt marker is written before anything is consumed, so it keeps
	// the caller's cancellation and deadline.
	if ok, err := st.UpdateUserGitHubOAuth(ctx, row.UserID, store.UserGitHubOAuthCond{Generation: row.Generation, Status: guardStatus},
		store.UserGitHubOAuthPatch{RefreshAttemptStarted: &now}); err != nil || !ok {
		return nil, 0, ErrGitHubRefreshFailed
	}
	// From here the exchange may consume the refresh token, so the rest of the
	// sequence must not be cut short by the caller's cancellation (a lost
	// response would burn the grant). It runs under a Hub-owned deadline so it
	// cannot hold the per-user lock indefinitely.
	ctx, cancelDetached := context.WithTimeout(context.WithoutCancel(base), githubOAuthDetachedBudget)
	defer cancelDetached()
	resp, err := s.tokenRequest(ctx, cfg, "refresh", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if err != nil {
		var ae *githubOAuthAPIError
		switch {
		case errors.As(err, &ae) && ae.Code == "bad_refresh_token":
			return nil, 0, errBadRefreshToken
		case errors.As(err, &ae):
			return nil, 0, ErrGitHubOAuthMisconfigured
		default:
			return nil, 0, ErrGitHubRefreshFailed
		}
	}
	// No network or blocking I/O between here and the commit.
	g, err := parseGrant(resp, time.Now())
	if err != nil {
		s.bestEffortRevoke(ctx, cfg, "token", resp.AccessToken)
		return nil, 0, ErrGitHubOAuthMisconfigured
	}
	sealed, err := s.sealGrant(cfg, g)
	if err != nil {
		s.abandonRotatedGrant(base, cfg, row, guardStatus, g, "refresh_seal_failed")
		return nil, 0, ErrGitHubTokenUnavailable
	}
	refreshedAt := time.Now()
	reason := "rotated"
	patch := store.UserGitHubOAuthPatch{BumpGeneration: true, Tokens: sealed, LastRefreshed: &refreshedAt, StatusReason: &reason, ClearRefreshAttempt: true}
	var commitErr error
	for attempt := 0; attempt <= len(githubOAuthCommitRetryDelays); attempt++ {
		if attempt > 0 {
			time.Sleep(githubOAuthCommitRetryDelays[attempt-1])
		}
		if h := s.githubOAuthTestHooks; h != nil && h.CommitFault != nil {
			if commitErr = h.CommitFault(attempt); commitErr != nil {
				continue
			}
		}
		var ok bool
		ok, commitErr = st.UpdateUserGitHubOAuth(ctx, row.UserID, store.UserGitHubOAuthCond{Generation: row.Generation, Status: guardStatus}, patch)
		if commitErr == nil && ok {
			if h := s.githubOAuthTestHooks; h != nil && h.LostCommitAck != nil {
				if commitErr = h.LostCommitAck(attempt); commitErr != nil {
					continue
				}
			}
			return g, row.Generation + 1, nil
		}
		if commitErr == nil {
			// The CAS missed. A write whose acknowledgement was lost may
			// still have landed; only an unpersisted grant is abandoned.
			if committed, known := s.rotationCommitted(ctx, row, guardStatus, g); committed {
				return g, row.Generation + 1, nil
			} else if !known {
				return s.rotationOutcomeUnknown(row, g)
			}
			s.abandonRotatedGrant(base, cfg, row, guardStatus, g, "refresh_commit_conflict")
			return nil, 0, ErrGitHubTokenUnavailable
		}
	}
	if committed, known := s.rotationCommitted(ctx, row, guardStatus, g); committed {
		return g, row.Generation + 1, nil
	} else if !known {
		return s.rotationOutcomeUnknown(row, g)
	}
	slog.Error("github oauth refresh commit failed after exchange", "user_id", row.UserID, "attempts", len(githubOAuthCommitRetryDelays)+1)
	oauthMetrics.inc(MetricGitHubOAuthRefreshFailure, "commit_failed")
	// The exchange consumed the stored refresh token, so the stored grant is
	// dead and the new one was never persisted (contract §3.4 step 8): revoke
	// the orphaned token, then force re-auth rather than leaving a row whose
	// refresh token will fail forever. A revoking row stays revoking so the
	// disconnect sweep can finish it.
	s.abandonRotatedGrant(base, cfg, row, guardStatus, g, "refresh_commit_failed")
	return nil, 0, ErrGitHubTokenUnavailable
}

// abandonRotatedGrant handles a refresh exchange whose new grant could not be
// persisted: the stored refresh token is consumed, so revoke the orphaned
// access token, zero it, and force re-auth (a revoking row stays revoking so
// the disconnect sweep can finish it).
func (s *Server) abandonRotatedGrant(ctx context.Context, cfg githubOAuthSettings, row *store.UserGitHubOAuth, guardStatus string, g *oauthGrant, reason string) {
	st := s.githubOAuthStore()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), githubOAuthDetachedBudget)
	defer cancel()
	s.bestEffortRevoke(ctx, cfg, "token", g.Access)
	*g = oauthGrant{}
	if guardStatus == store.GitHubOAuthStatusRevoking {
		return
	}
	if ok, err := st.UpdateUserGitHubOAuth(ctx, row.UserID, store.UserGitHubOAuthCond{Generation: row.Generation, Status: guardStatus},
		store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusReauthRequired, BumpGeneration: true, WipeTokens: true, StatusReason: &reason, ClearRefreshAttempt: true}); err != nil {
		slog.Error("github oauth: could not mark reauth_required after failed rotation", "user_id", row.UserID, "error", err)
	} else if ok {
		oauthMetrics.inc(MetricGitHubOAuthReauthRequired, "")
	}
}

// rotationCommitted reports whether the rotation commit for g actually landed
// (a write whose acknowledgement was lost): the row is one generation ahead,
// in the guarded status, and holds g's access token. known is false when the
// row could not be read, so the outcome is undecided.
func (s *Server) rotationCommitted(ctx context.Context, row *store.UserGitHubOAuth, guardStatus string, g *oauthGrant) (committed, known bool) {
	cur, err := s.githubOAuthStore().GetUserGitHubOAuth(ctx, row.UserID)
	if err != nil {
		return false, false
	}
	if cur.Generation != row.Generation+1 || cur.Status != guardStatus || cur.AccessTokenEnc == "" {
		return false, true
	}
	access, err := s.cipher.Decrypt(cur.AccessTokenEnc)
	return err == nil && access == g.Access, true
}

// rotationOutcomeUnknown fails closed without revoking or marking reauth: the
// commit may have landed, so the new token must stay valid. The next call
// re-reads the row and converges.
func (s *Server) rotationOutcomeUnknown(row *store.UserGitHubOAuth, g *oauthGrant) (*oauthGrant, int64, error) {
	slog.Error("github oauth refresh commit outcome unknown; not revoking", "user_id", row.UserID)
	oauthMetrics.inc(MetricGitHubOAuthRefreshFailure, "commit_unknown")
	*g = oauthGrant{}
	return nil, 0, ErrGitHubTokenUnavailable
}

// disconnectGitHubOAuth implements contract §3.6. A nil error means the row
// is unconnected (204). ErrGitHubRevokePending maps to 502
// github_revoke_pending.
var ErrGitHubRevokePending = errors.New("github oauth: revoke pending")

func (s *Server) disconnectGitHubOAuth(ctx context.Context, cfg githubOAuthSettings, userID string) error {
	return s.disconnectGitHubOAuthExpecting(ctx, cfg, userID, nil)
}

// disconnectGitHubOAuthExpecting is disconnectGitHubOAuth for the retry sweep:
// when expectRevokingGen is set, the row must still be revoking at exactly that
// generation under the lock, otherwise the snapshot is stale (a disconnect
// finished and the user may have reconnected) and nothing is touched.
func (s *Server) disconnectGitHubOAuthExpecting(ctx context.Context, cfg githubOAuthSettings, userID string, expectRevokingGen *int64) error {
	err := s.disconnectGitHubOAuthInner(ctx, cfg, userID, expectRevokingGen)
	switch {
	case err == nil:
		oauthMetrics.inc(MetricGitHubOAuthDisconnect, "success")
	case errors.Is(err, ErrGitHubRevokePending):
		oauthMetrics.inc(MetricGitHubOAuthDisconnect, "revoke_pending")
	case errors.Is(err, ErrOAuthBusy):
		oauthMetrics.inc(MetricGitHubOAuthDisconnect, "busy")
	default:
		oauthMetrics.inc(MetricGitHubOAuthDisconnect, "error")
	}
	return err
}

func (s *Server) disconnectGitHubOAuthInner(ctx context.Context, cfg githubOAuthSettings, userID string, expectRevokingGen *int64) error {
	st := s.githubOAuthStore()
	return s.githubOAuthLocker().withLock(ctx, userID, func(ctx context.Context) error {
		row, err := st.GetUserGitHubOAuth(ctx, userID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if expectRevokingGen != nil && (row.Status != store.GitHubOAuthStatusRevoking || row.Generation != *expectRevokingGen) {
			return nil
		}
		if row.Status == store.GitHubOAuthStatusUnconnected {
			return nil
		}
		if row.Status != store.GitHubOAuthStatusRevoking {
			reason := "user_disconnect"
			ok, err := st.UpdateUserGitHubOAuth(ctx, userID, store.UserGitHubOAuthCond{Generation: row.Generation, Status: row.Status},
				store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusRevoking, BumpGeneration: true, StatusReason: &reason})
			if err != nil {
				return err
			}
			if !ok {
				return ErrOAuthBusy
			}
			row.Status, row.Generation = store.GitHubOAuthStatusRevoking, row.Generation+1
		}
		confirm := func(reason string) error {
			ok, err := st.UpdateUserGitHubOAuth(ctx, userID, store.UserGitHubOAuthCond{Generation: row.Generation, Status: store.GitHubOAuthStatusRevoking},
				store.UserGitHubOAuthPatch{Status: store.GitHubOAuthStatusUnconnected, WipeTokens: true, StatusReason: &reason, ClearRefreshAttempt: true})
			if err != nil {
				return err
			}
			if !ok {
				return ErrOAuthBusy
			}
			return nil
		}
		now := time.Now()
		if row.AccessTokenEnc == "" {
			return confirm("revoke_not_needed")
		}
		access, derr := s.cipher.Decrypt(row.AccessTokenEnc)
		if derr != nil {
			// A decrypt failure does not show the grant is gone: keep the row
			// revoking (ciphertext intact) so a restored key lets the sweep retry.
			slog.Error("github oauth: cannot decrypt token during disconnect", "user_id", userID)
			return ErrGitHubRevokePending
		}
		if row.AccessTokenExpiresAt != nil && !row.AccessTokenExpiresAt.After(now) {
			if row.RefreshTokenExpiresAt == nil || !row.RefreshTokenExpiresAt.After(now) || row.RefreshTokenEnc == "" {
				return confirm("revoke_not_needed")
			}
			g, gen, rerr := s.rotateLocked(ctx, cfg, row, store.GitHubOAuthStatusRevoking)
			switch {
			case errors.Is(rerr, errBadRefreshToken):
				return confirm("revoke_not_needed")
			case rerr != nil:
				return ErrGitHubRevokePending
			}
			access, row.Generation = g.Access, gen
		}
		rerr := s.revokeAtGitHub(ctx, cfg, "grant", access)
		if rerr == nil {
			return confirm("revoke_confirmed")
		}
		if errors.Is(rerr, errGitHubRevokeRejected) {
			slog.Error("github oauth: grant revoke rejected by GitHub", "user_id", userID)
		}
		return ErrGitHubRevokePending
	})
}

// Sweep retry pacing (contract §3.6): a user whose retry keeps failing is
// retried at exponentially growing intervals, and a tick stops before it can
// overrun the one-minute schedule interval.
var (
	githubOAuthSweepBackoffBase = time.Minute
	githubOAuthSweepBackoffMax  = 30 * time.Minute
	githubOAuthSweepTickBudget  = 50 * time.Second
)

type githubOAuthSweepEntry struct {
	attempts int
	nextAt   time.Time
}

// githubOAuthSweepState is in-memory only; losing it on restart merely
// restarts the backoff.
type githubOAuthSweepState struct {
	mu      sync.Mutex
	entries map[string]githubOAuthSweepEntry
}

func (st *githubOAuthSweepState) due(userID string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	e, ok := st.entries[userID]
	return !ok || !now.Before(e.nextAt)
}

func (st *githubOAuthSweepState) failed(userID string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.entries == nil {
		st.entries = map[string]githubOAuthSweepEntry{}
	}
	e := st.entries[userID]
	e.attempts++
	d := githubOAuthSweepBackoffMax
	if e.attempts < 16 {
		if v := githubOAuthSweepBackoffBase << (e.attempts - 1); v < d {
			d = v
		}
	}
	e.nextAt = now.Add(d)
	st.entries[userID] = e
}

func (st *githubOAuthSweepState) clear(userID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.entries, userID)
}

// sweepRevokingGitHubOAuth retries stuck disconnects (contract §3.6).
func (s *Server) sweepRevokingGitHubOAuth(ctx context.Context) {
	st := s.githubOAuthStore()
	cfg, herr := s.githubOAuthReady()
	if st == nil || herr != nil {
		return
	}
	rows, err := st.ListRevokingUserGitHubOAuth(ctx, time.Now().Add(-githubOAuthRevokeSweepAge))
	if err != nil {
		slog.Error("github oauth revoke sweep: list failed", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, githubOAuthSweepTickBudget)
	defer cancel()
	pending := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		pending[r.UserID] = struct{}{}
		if ctx.Err() != nil {
			break
		}
		if !s.githubOAuthSweep.due(r.UserID, time.Now()) {
			continue
		}
		gen := r.Generation
		if err := s.disconnectGitHubOAuthExpecting(ctx, cfg, r.UserID, &gen); err != nil {
			s.githubOAuthSweep.failed(r.UserID, time.Now())
			oauthMetrics.inc(MetricGitHubOAuthRevokeRetry, "pending")
			slog.Warn("github oauth revoke sweep: retry pending", "user_id", r.UserID, "error", err)
			continue
		}
		s.githubOAuthSweep.clear(r.UserID)
	}
	s.githubOAuthSweep.mu.Lock()
	for id := range s.githubOAuthSweep.entries {
		if _, ok := pending[id]; !ok {
			delete(s.githubOAuthSweep.entries, id)
		}
	}
	s.githubOAuthSweep.mu.Unlock()
}

const githubOAuthRevokeSweepName = "github-oauth-revoke-retry"

func (s *Server) registerGitHubOAuthRevokeSweep() {
	s.mu.RLock()
	sched := s.scheduler
	s.mu.RUnlock()
	if sched == nil {
		return
	}
	sched.UpsertRecurringSingleton(githubOAuthRevokeSweepName, 1, store.LockGitHubOAuthRevokeRetry, s.sweepRevokingGitHubOAuth)
}
