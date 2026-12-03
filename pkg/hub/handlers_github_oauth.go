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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// =============================================================================
// /api/v1/github-oauth/* (docs/specs/github-oauth-broker-contract.md §6)
// =============================================================================

const (
	githubOAuthStateCookie   = "scion_github_oauth_state"
	githubOAuthCookiePath    = "/api/v1/github-oauth"
	githubOAuthStateTTL      = 10 * time.Minute
	githubOAuthDefaultReturn = "/profile/github"
	githubOAuthReturnMaxLen  = 512
)

// returnToPattern: a single-slash-rooted path; second char may not be / or \.
var returnToPattern = regexp.MustCompile(`^/[^/\\]`)

// validReturnTo enforces the §6.1 open-redirect rules.
func validReturnTo(p string) bool {
	if p == "/" {
		return true
	}
	if len(p) > githubOAuthReturnMaxLen || !returnToPattern.MatchString(p) {
		return false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	return !strings.Contains(p, "//")
}

type githubOAuthStatePayload struct {
	State    string `json:"s"`
	Verifier string `json:"v"`
	UserID   string `json:"u"`
	ReturnTo string `json:"r"`
	Expires  int64  `json:"e"`
	Kid      string `json:"k,omitempty"`
}

// deriveOAuthCookieKey derives the cookie HMAC key from signing-key material.
func deriveOAuthCookieKey(material []byte) []byte {
	m := hmac.New(sha256.New, material)
	m.Write([]byte("scion-github-oauth-state-v1"))
	return m.Sum(nil)
}

// githubOAuthCookieKey derives the cookie HMAC key from the Hub user-token
// signing key (shared by all replicas), never from the OAuth client secret
// or the ValueCipher. Managed-keyring Hubs use the active ring generation;
// kid names it so verification can select the same generation.
func (s *Server) githubOAuthCookieKey() (key []byte, kid string, ok bool) {
	us := s.userTokenService
	if us == nil {
		return nil, "", false
	}
	if us.ring != nil {
		active, err := us.ring.ring.Active(us.ring.purpose, us.clock())
		if err != nil {
			return nil, "", false
		}
		return deriveOAuthCookieKey(active.Bytes()), active.ID, true
	}
	if len(us.config.SigningKey) == 0 {
		return nil, "", false
	}
	return deriveOAuthCookieKey(us.config.SigningKey), "", true
}

// githubOAuthCookieVerifyKeys returns the keys that may verify a cookie
// signed under kid (ring mode: every eligible generation; legacy: the key).
func (s *Server) githubOAuthCookieVerifyKeys(kid string) [][]byte {
	us := s.userTokenService
	if us == nil {
		return nil
	}
	if us.ring != nil {
		var out [][]byte
		for _, k := range us.ring.ring.Candidates(us.ring.purpose, kid, us.clock()) {
			out = append(out, deriveOAuthCookieKey(k.Bytes()))
		}
		return out
	}
	if len(us.config.SigningKey) == 0 {
		return nil
	}
	return [][]byte{deriveOAuthCookieKey(us.config.SigningKey)}
}

func signOAuthState(key []byte, p githubOAuthStatePayload) string {
	raw, _ := json.Marshal(p)
	body := base64.RawURLEncoding.EncodeToString(raw)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Server) verifyOAuthState(v string, now time.Time) (githubOAuthStatePayload, bool) {
	var p githubOAuthStatePayload
	body, sig, ok := strings.Cut(v, ".")
	if !ok {
		return p, false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	raw, err2 := base64.RawURLEncoding.DecodeString(body)
	if err != nil || err2 != nil || json.Unmarshal(raw, &p) != nil {
		return githubOAuthStatePayload{}, false
	}
	verified := false
	for _, key := range s.githubOAuthCookieVerifyKeys(p.Kid) {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(body))
		if subtle.ConstantTimeCompare(m.Sum(nil), got) == 1 {
			verified = true
			break
		}
	}
	if !verified || now.Unix() > p.Expires {
		return githubOAuthStatePayload{}, false
	}
	return p, true
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func clearOAuthStateCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: githubOAuthStateCookie, Value: "", Path: githubOAuthCookiePath, MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

func writeOAuthHTTPError(w http.ResponseWriter, e *githubOAuthHTTPError) {
	if e.RetryAfter {
		w.Header().Set("Retry-After", "1")
	}
	var details map[string]interface{}
	if e.Details != nil {
		details = e.Details
	}
	writeError(w, e.Status, e.Code, e.Message, details)
}

// requireGitHubOAuthUser admits an interactive user session (or CLI user
// bearer); agents get 403.
func (s *Server) requireGitHubOAuthUser(w http.ResponseWriter, r *http.Request) (UserIdentity, bool) {
	return s.requireSessionCredentialFor(w, r.Context(), authzop.ReasonInteractiveState)
}

// handleGitHubOAuthAuthorize: GET /api/v1/github-oauth/authorize.
func (s *Server) handleGitHubOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !s.experimentEnabled(experiments.GitHubUserOAuth) {
		NotFound(w, "route")
		return
	}
	user, ok := s.requireGitHubOAuthUser(w, r)
	if !ok {
		return
	}
	returnTo := r.URL.Query().Get("return_to")
	if returnTo == "" {
		returnTo = githubOAuthDefaultReturn
	} else if !validReturnTo(returnTo) {
		writeError(w, http.StatusBadRequest, "invalid_request", "return_to must be a local path", map[string]interface{}{"field": "return_to"})
		return
	}
	cfg, herr := s.githubOAuthReady()
	key, kid, haveKey := s.githubOAuthCookieKey()
	if herr != nil || !haveKey {
		writeOAuthHTTPError(w, oauthErr(http.StatusServiceUnavailable, "github_oauth_not_configured", "GitHub OAuth is not configured"))
		return
	}
	if row, err := s.githubOAuthStore().GetUserGitHubOAuth(r.Context(), user.ID()); err == nil && row.Status == store.GitHubOAuthStatusRevoking {
		writeOAuthHTTPError(w, oauthErr(http.StatusConflict, "github_disconnect_pending", "a GitHub disconnect is still being completed"))
		return
	}
	state, err1 := randomURLToken(32)
	verifier, err2 := randomURLToken(48)
	if err1 != nil || err2 != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to start GitHub authorization", nil)
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	http.SetCookie(w, &http.Cookie{
		Name: githubOAuthStateCookie, Path: githubOAuthCookiePath, MaxAge: int(githubOAuthStateTTL.Seconds()),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
		Value: signOAuthState(key, githubOAuthStatePayload{State: state, Verifier: verifier, UserID: user.ID(), ReturnTo: returnTo, Kid: kid,
			Expires: time.Now().Add(githubOAuthStateTTL).Unix()}),
	})
	q := url.Values{}
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURL)
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("allow_signup", "false")
	http.Redirect(w, r, cfg.WebBase+"/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

// oauthCallbackFail renders a callback failure: a redirect to return_to for
// browser navigations with a verified state cookie, else the JSON envelope.
func oauthCallbackFail(w http.ResponseWriter, r *http.Request, returnTo string, e *githubOAuthHTTPError) {
	if returnTo != "" && validReturnTo(returnTo) && !strings.Contains(r.Header.Get("Accept"), "application/json") {
		u, err := url.Parse(returnTo)
		if err == nil {
			q := u.Query()
			q.Set("github_oauth", "error")
			q.Set("github_oauth_code", e.Code)
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
	}
	writeOAuthHTTPError(w, e)
}

// handleGitHubOAuthCallback: GET /api/v1/github-oauth/callback.
func (s *Server) handleGitHubOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !s.experimentEnabled(experiments.GitHubUserOAuth) {
		NotFound(w, "route")
		return
	}
	user, ok := s.requireGitHubOAuthUser(w, r)
	if !ok {
		return
	}
	clearOAuthStateCookie(w)
	invalid := oauthErr(http.StatusBadRequest, "invalid_state", "the authorization state is missing, expired or invalid")
	if _, _, haveKey := s.githubOAuthCookieKey(); !haveKey {
		writeOAuthHTTPError(w, oauthErr(http.StatusServiceUnavailable, "github_oauth_not_configured", "GitHub OAuth is not configured"))
		return
	}
	c, err := r.Cookie(githubOAuthStateCookie)
	if err != nil {
		writeOAuthHTTPError(w, invalid)
		return
	}
	st, valid := s.verifyOAuthState(c.Value, time.Now())
	q := r.URL.Query()
	if !valid || st.UserID != user.ID() || subtle.ConstantTimeCompare([]byte(st.State), []byte(q.Get("state"))) != 1 || st.State == "" {
		writeOAuthHTTPError(w, invalid)
		return
	}
	fail := func(e *githubOAuthHTTPError) { oauthCallbackFail(w, r, st.ReturnTo, e) }

	if gerr := q.Get("error"); gerr != "" {
		fail(oauthErr(http.StatusBadRequest, "github_denied", "GitHub authorization was not granted"))
		return
	}
	cfg, herr := s.githubOAuthReady()
	if herr != nil {
		fail(herr)
		return
	}
	code := q.Get("code")
	if code == "" {
		fail(oauthErr(http.StatusBadRequest, "invalid_grant", "the authorization code is invalid or expired"))
		return
	}
	ctx := r.Context()
	if he := s.connectGitHubOAuth(ctx, cfg, user.ID(), code, st.Verifier); he != nil {
		fail(he)
		return
	}
	http.Redirect(w, r, st.ReturnTo, http.StatusFound)
}

// githubOAuthStatusResponse is the GET /status body (no token fields).
type githubOAuthStatusResponse struct {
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

// handleGitHubOAuthStatus: GET /api/v1/github-oauth/status. Pure DB read.
func (s *Server) handleGitHubOAuthStatus(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireGitHubOAuthUser(w, r)
	if !ok {
		return
	}
	// A configuration failure must not hide an existing grant: read the row
	// either way and only report configured=false.
	_, herr := s.githubOAuthReady()
	configured := herr == nil
	experimentDisabled := configured && !s.experimentEnabled(experiments.GitHubUserOAuth)
	if s.githubOAuthStore() == nil {
		writeJSON(w, http.StatusOK, githubOAuthStatusResponse{Configured: configured, ExperimentDisabled: experimentDisabled, Status: store.GitHubOAuthStatusUnconnected})
		return
	}
	row, err := s.githubOAuthStore().GetUserGitHubOAuth(r.Context(), user.ID())
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, githubOAuthStatusResponse{Configured: configured, ExperimentDisabled: experimentDisabled, Status: store.GitHubOAuthStatusUnconnected})
		return
	}
	if err != nil {
		slog.Error("github oauth status read failed", "user_id", user.ID(), "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to read GitHub connection", nil)
		return
	}
	resp := githubOAuthStatusResponse{Configured: configured, ExperimentDisabled: experimentDisabled, Status: row.Status, Connected: row.Status == store.GitHubOAuthStatusConnected,
		Generation: row.Generation, StatusReason: row.StatusReason}
	if resp.Connected || row.Status == store.GitHubOAuthStatusReauthRequired {
		resp.GitHubLogin, resp.GitHubUserID, resp.DisplayName, resp.NoreplyEmail = row.GitHubLogin, row.GitHubUserID, row.DisplayName, row.NoreplyEmail
	}
	if resp.Connected {
		resp.AccessTokenExpiresAt, resp.RefreshTokenExpiresAt = row.AccessTokenExpiresAt, row.RefreshTokenExpiresAt
		resp.ConnectedAt, resp.LastRefreshedAt = row.ConnectedAt, row.LastRefreshedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGitHubOAuthDisconnect: DELETE /api/v1/github-oauth.
func (s *Server) handleGitHubOAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	user, ok := s.requireGitHubOAuthUser(w, r)
	if !ok {
		return
	}
	cfg, herr := s.githubOAuthReady()
	if herr != nil {
		writeOAuthHTTPError(w, herr)
		return
	}
	switch err := s.disconnectGitHubOAuth(r.Context(), cfg, user.ID()); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrGitHubRevokePending):
		writeError(w, http.StatusBadGateway, "github_revoke_pending", "GitHub revocation is pending and will be retried", map[string]interface{}{"status": store.GitHubOAuthStatusRevoking})
	case errors.Is(err, ErrOAuthBusy):
		e := oauthErr(http.StatusServiceUnavailable, "github_oauth_busy", "GitHub OAuth is busy, retry shortly")
		e.RetryAfter = true
		writeOAuthHTTPError(w, e)
	default:
		slog.Error("github oauth disconnect failed", "user_id", user.ID(), "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to disconnect GitHub", nil)
	}
}
