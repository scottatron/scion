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
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrCodeGitHubAuthRequired is the error code of a launch/start/create that
// needs a connected GitHub account (contract §7.3).
const ErrCodeGitHubAuthRequired = "github_auth_required"

const githubOAuthConnectURL = "/api/v1/github-oauth/authorize"

// githubAuthRequiredError reports that a "user" GitHub token agent cannot be
// created or started because its origin user has no usable GitHub grant. It
// aborts the dispatch (dispatchFatalError); no ghs_ or PAT is substituted.
type githubAuthRequiredError struct {
	Status string // "unconnected" | "reauth_required"
}

func (e *githubAuthRequiredError) Error() string {
	return "github_auth_required: connect GitHub to continue (" + e.Status + ")"
}

// FailsDispatch marks the error as aborting the dispatch.
func (e *githubAuthRequiredError) FailsDispatch() {}

// Details is the 409 response details.
func (e *githubAuthRequiredError) Details() map[string]interface{} {
	return map[string]interface{}{"status": e.Status, "connect_url": githubOAuthConnectURL}
}

// githubUserTokenUnavailableError is a transient/config failure to obtain a
// user token for dispatch. The dispatch fails closed.
type githubUserTokenUnavailableError struct{ cause error }

func (e *githubUserTokenUnavailableError) Error() string {
	return "github user token unavailable: " + e.cause.Error()
}
func (e *githubUserTokenUnavailableError) Unwrap() error  { return e.cause }
func (e *githubUserTokenUnavailableError) FailsDispatch() {}

// githubAuthRequiredFromBrokerErr maps a broker error to the 409 error for
// disconnected/reauth cases, or nil.
func githubAuthRequiredFromBrokerErr(err error) *githubAuthRequiredError {
	switch {
	case errors.Is(err, ErrGitHubReauthRequired):
		return &githubAuthRequiredError{Status: store.GitHubOAuthStatusReauthRequired}
	case errors.Is(err, ErrGitHubDisconnected):
		return &githubAuthRequiredError{Status: "unconnected"}
	}
	return nil
}

// stripUserOAuthBlockedMaterial drops every GitHub token door key from the
// dispatch payload for a "user" agent so only the broker token can supply
// GITHUB_TOKEN. It is the user-mode counterpart of
// stripNonInstallationGitHubMaterial with the wider key set (contract §4).
func stripUserOAuthBlockedMaterial(
	resolvedEnv map[string]string,
	envClassifications *map[string]api.EnvKind,
	resolvedSecrets []ResolvedSecret,
	asNeededKeys []string,
) ([]ResolvedSecret, []string) {
	for k := range resolvedEnv {
		if isBlockedGitHubUserOAuthKey(k) {
			delete(resolvedEnv, k)
		}
	}
	if envClassifications != nil && *envClassifications != nil {
		for k := range *envClassifications {
			if isBlockedGitHubUserOAuthKey(k) {
				delete(*envClassifications, k)
			}
		}
	}
	if len(resolvedSecrets) > 0 {
		kept := resolvedSecrets[:0:len(resolvedSecrets)]
		for _, s := range resolvedSecrets {
			if isBlockedGitHubUserOAuthSecret(s.Type, s.Name, s.Target) {
				continue
			}
			kept = append(kept, s)
		}
		if len(kept) == 0 {
			resolvedSecrets = nil
		} else {
			resolvedSecrets = kept
		}
	}
	if len(asNeededKeys) > 0 {
		keptKeys := make([]string, 0, len(asNeededKeys))
		for _, k := range asNeededKeys {
			if !isBlockedGitHubUserOAuthKey(k) {
				keptKeys = append(keptKeys, k)
			}
		}
		asNeededKeys = keptKeys
	}
	return resolvedSecrets, asNeededKeys
}

// isBlockedGitHubUserOAuthSecret is isBlockedInstallationGitHubSecret with the
// user-mode key set (matched against both Name and Target).
func isBlockedGitHubUserOAuthSecret(secretType, name, target string) bool {
	if isBlockedGitHubUserOAuthKey(name) || isBlockedGitHubUserOAuthKey(target) {
		return true
	}
	return secretType == store.SecretTypeFile && api.IsBlockedInstallationGitHubCredentialFileTarget(target)
}

// deliverUserGitHubToken is deliverGitHubToken's "user" branch (contract
// §7.3): it strips every other GitHub token door, resolves the origin user's
// ghu_ through the broker and injects it as GITHUB_TOKEN. Any failure aborts
// the dispatch; it never falls back to ghs_ or a PAT.
func (d *HTTPAgentDispatcher) deliverUserGitHubToken(
	ctx context.Context,
	agent *store.Agent,
	resolvedEnv map[string]string,
	envClassifications *map[string]api.EnvKind,
	resolvedSecrets []ResolvedSecret,
	asNeededKeys []string,
	operation string,
) ([]ResolvedSecret, []string, error) {
	resolvedSecrets, asNeededKeys = stripUserOAuthBlockedMaterial(resolvedEnv, envClassifications, resolvedSecrets, asNeededKeys)
	origin := resolveOriginUserID(agent)
	// A user token that cannot be refreshed or cut off on disconnect would
	// outlive the grant, so roles without the refresh scope are refused.
	if role, _ := agentRoleAndScopes(agent); !slices.Contains(ScopesForRole(role), ScopeAgentTokenRefresh) {
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: errUserModeRoleCannotRefresh}
	}
	if err := verifyUserModeLineage(ctx, d.store, agent); err != nil {
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: err}
	}
	if d.userGitHubTokens == nil {
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: ErrGitHubOAuthNotConfigured}
	}
	if d.githubAppAPIBase == nil {
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: errUserModeOAuthHostMismatch}
	}
	// Snapshot the installation host once: clone credentials are bound to it.
	appBase := d.githubAppAPIBase()
	tok, err := d.userGitHubTokens(ctx, origin)
	if err != nil {
		if ae := githubAuthRequiredFromBrokerErr(err); ae != nil {
			return resolvedSecrets, asNeededKeys, ae
		}
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: err}
	}
	// The grant's own issuer is the source of truth: a ghu_ issued by a
	// different instance than the installation host must never be sent there.
	if tok.IssuerAPIBase == "" || tok.IssuerAPIBase != appBase {
		return resolvedSecrets, asNeededKeys, &githubUserTokenUnavailableError{cause: errUserModeOAuthHostMismatch}
	}
	d.bindUserTokenAPIBase(ctx, agent, tok.IssuerAPIBase)
	if resolvedEnv == nil {
		return resolvedSecrets, asNeededKeys, nil
	}
	resolvedEnv["GITHUB_TOKEN"] = tok.Token
	classifyEnv(envClassifications, "GITHUB_TOKEN", api.EnvKindSecretInjected)
	plain := map[string]string{
		"SCION_GITHUB_APP_ENABLED":      "true",
		"SCION_GITHUB_TOKEN_EXPIRY":     tok.ExpiresAt.UTC().Format(time.RFC3339),
		"SCION_GITHUB_TOKEN_PATH":       "/tmp/.github-token",
		"SCION_GITHUB_TOKEN_GENERATION": strconv.FormatInt(tok.Generation, 10),
		"SCION_GITHUB_USER_LOGIN":       tok.Identity.GitHubLogin,
		"SCION_GITHUB_USER_ID":          strconv.FormatInt(tok.Identity.GitHubUserID, 10),
		"SCION_GITHUB_USER_NAME":        tok.Identity.Name,
		"SCION_GITHUB_USER_EMAIL":       tok.Identity.Email,
	}
	for k, v := range plain {
		resolvedEnv[k] = v
		classifyEnv(envClassifications, k, api.EnvKindPlain)
	}
	if d.debug {
		d.log.Debug(operation+": injected user GitHub token", "agent_id", agent.ID, "generation", tok.Generation)
	}
	return resolvedSecrets, asNeededKeys, nil
}

// bindUserTokenAPIBase records the OAuth instance the delivered token came
// from on the agent's applied config, in memory (the dispatching caller
// writes the config) and, when the stored row lags, directly so start and
// restart paths that do not rewrite it still persist the binding. The direct
// write is best-effort: a lost race leaves the caller's write to carry it.
func (d *HTTPAgentDispatcher) bindUserTokenAPIBase(ctx context.Context, agent *store.Agent, base string) {
	if agent.AppliedConfig == nil {
		return
	}
	agent.AppliedConfig.GitHubUserTokenAPIBase = base
	if d.store == nil || agent.ID == "" {
		return
	}
	fresh, err := d.store.GetAgent(ctx, agent.ID)
	if err != nil || fresh.AppliedConfig == nil || fresh.AppliedConfig.GitHubUserTokenAPIBase == base {
		return
	}
	fresh.AppliedConfig.GitHubUserTokenAPIBase = base
	version, err := d.store.UpdateAgentConfig(ctx, fresh.ID, fresh.StateVersion, fresh.AppliedConfig, fresh.PendingConfig)
	if err != nil {
		return
	}
	if agent.StateVersion == fresh.StateVersion {
		agent.StateVersion = version
	}
}

// validGitHubTokenPreferenceInput reports whether v is an accepted create
// input value for githubToken ("" means omitted).
func validGitHubTokenPreferenceInput(v string) bool {
	switch v {
	case "", DispatchAgentGitHubTokenInstallation, DispatchAgentGitHubTokenUserPreferred, DispatchAgentGitHubTokenUser:
		return true
	}
	return false
}

// githubOAuthConnectedStatus returns nil when userID has a connected grant,
// else the 409 error carrying its status (unconnected | reauth_required).
func (s *Server) githubOAuthConnectedStatus(ctx context.Context, userID string) error {
	st := s.githubOAuthStore()
	if st == nil || userID == "" {
		return &githubAuthRequiredError{Status: "unconnected"}
	}
	row, err := st.GetUserGitHubOAuth(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return &githubAuthRequiredError{Status: "unconnected"}
		}
		return err
	}
	switch row.Status {
	case store.GitHubOAuthStatusConnected:
		return nil
	case store.GitHubOAuthStatusReauthRequired:
		return &githubAuthRequiredError{Status: store.GitHubOAuthStatusReauthRequired}
	}
	return &githubAuthRequiredError{Status: "unconnected"}
}

// writeGitHubAuthRequired answers 409 github_auth_required.
func writeGitHubAuthRequired(w http.ResponseWriter, e *githubAuthRequiredError) {
	writeError(w, http.StatusConflict, ErrCodeGitHubAuthRequired, "Connect GitHub to continue", e.Details())
}

// githubUserDefaultEligible reports whether an omitted githubToken defaults
// to "user" for origin on project (contract §8.1): OAuth configured, origin
// a human, project on the configured GitHub host, status connected.
func (s *Server) githubUserDefaultEligible(ctx context.Context, origin string, project *store.Project) bool {
	if origin == "" || project == nil {
		return false
	}
	if _, herr := s.githubOAuthReady(); herr != nil {
		return false
	}
	u, err := s.store.GetUser(ctx, origin)
	if err != nil || !u.IsHumanKind() {
		return false
	}
	if !s.brokeredTokenMatchesAppHost() || !personalTokenHostAllowed(project.GitRemote, s.personalTokenGitHubHost()) {
		return false
	}
	return s.githubOAuthConnectedStatus(ctx, origin) == nil
}

// roleCanRefreshGitHubUserToken reports whether role carries
// ScopeAgentTokenRefresh, the precondition deliverUserGitHubToken enforces.
// The automatic "user" default applies only to such roles so omitted
// githubToken never turns a valid create into a dispatch failure.
func roleCanRefreshGitHubUserToken(role AgentRole) bool {
	return slices.Contains(ScopesForRole(role), ScopeAgentTokenRefresh)
}

// parentAgentUsesUserGitHubToken reports whether the creating principal is an
// agent carrying GitHubTokenPreference == "user".
func (s *Server) parentAgentUsesUserGitHubToken(ctx context.Context, auth FireAuthority) (bool, error) {
	if auth.PrincipalKind != store.DelegationPrincipalAgent {
		return false, nil
	}
	if auth.agent != nil {
		return usesUserOAuthGitHubToken(auth.agent), nil
	}
	a, err := s.store.GetAgent(ctx, auth.PrincipalID)
	if err != nil {
		return false, err
	}
	return usesUserOAuthGitHubToken(a), nil
}

// errUserModeRoleCannotRefresh is returned when the agent's role lacks
// ScopeAgentTokenRefresh, so it could never rotate or be cut off.
var errUserModeRoleCannotRefresh = errors.New("agent role cannot refresh its GitHub token; user token mode requires a baseline or full role")

// errUserModeOAuthHostMismatch is returned when the OAuth issuer is not the
// GitHub instance the installation API (and so the clone remote) targets.
var errUserModeOAuthHostMismatch = errors.New("GitHub OAuth instance differs from the configured GitHub App instance; user token mode is unavailable")

// errUserModeLineage is returned when an agent is not entitled to its origin
// user's GitHub token: no origin, a non-"user" ancestor, or an inactive origin.
var errUserModeLineage = errors.New("agent is not entitled to the origin user's GitHub token")

// verifyUserModeLineage is the §7.1 entitlement check shared by refresh-token
// and the dispatcher: the origin must be set, every ancestor after the origin
// must itself be a "user"-mode agent, and the origin user must be active.
// Any lookup failure denies.
func verifyUserModeLineage(ctx context.Context, st store.Store, agent *store.Agent) error {
	if st == nil {
		return errUserModeLineage
	}
	origin := resolveOriginUserID(agent)
	if origin == "" {
		return errUserModeLineage
	}
	if len(agent.Ancestry) > 1 {
		for _, aid := range agent.Ancestry[1:] {
			anc, err := st.GetAgent(ctx, aid)
			if err != nil || !usesUserOAuthGitHubToken(anc) {
				return errUserModeLineage
			}
		}
	}
	if err := verifyUserModeDelegationChain(ctx, st, agent, origin); err != nil {
		return err
	}
	u, err := st.GetUser(ctx, origin)
	if err != nil || u == nil || u.Status != store.UserStatusActive {
		return errUserModeLineage
	}
	return nil
}

// verifyUserModeDelegationChain walks the agent's live active delegation
// edges (project scope) upward: every agent delegator must be a user-mode
// agent and the chain must end at a user delegator equal to origin. Ancestry
// records creation only, so a re-recorded delegator (e.g. a role change by
// another user) is caught here. A missing edge, lookup error, repeated agent
// or depth overrun denies.
func verifyUserModeDelegationChain(ctx context.Context, st store.Store, agent *store.Agent, origin string) error {
	cur := agent
	visited := map[string]bool{}
	for depth := 0; depth <= maxDelegationDepth; depth++ {
		if cur == nil || visited[cur.ID] {
			return errUserModeLineage
		}
		visited[cur.ID] = true
		all, err := st.GetDelegationEdgesForDelegate(ctx, store.DelegationPrincipalAgent, cur.ID)
		if err != nil {
			return errUserModeLineage
		}
		var active []*store.DelegationEdge
		for _, e := range filterEdgesByScope(all, store.RoleScopeProject, cur.ProjectID) {
			if e.Active {
				active = append(active, e)
			}
		}
		if len(active) != 1 {
			return errUserModeLineage
		}
		edge := active[0]
		switch edge.DelegatorType {
		case store.DelegationPrincipalUser:
			if edge.DelegatorID != origin {
				return errUserModeLineage
			}
			return nil
		case store.DelegationPrincipalAgent:
			anc, err := st.GetAgent(ctx, edge.DelegatorID)
			if err != nil || !usesUserOAuthGitHubToken(anc) {
				return errUserModeLineage
			}
			cur = anc
		default:
			return errUserModeLineage
		}
	}
	return errUserModeLineage
}

// handleUserGitHubTokenRefresh serves refresh-token for a "user" agent: the
// origin user's broker-managed ghu_ token (contract §7). It never mints an
// installation token and never returns the stored refresh token.
func (s *Server) handleUserGitHubTokenRefresh(w http.ResponseWriter, r *http.Request, agent *store.Agent, ident AgentIdentity) {
	ctx := r.Context()
	origin := resolveOriginUserID(agent)
	if origin == "" || ident.OriginUserID() != origin {
		Forbidden(w)
		return
	}
	if err := verifyUserModeLineage(ctx, s.store, agent); err != nil {
		Forbidden(w)
		return
	}

	tok, err := s.EnsureFreshUserGitHubToken(ctx, origin)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case errors.Is(err, ErrGitHubDisconnected):
			writeError(w, http.StatusUnauthorized, "github_auth_disconnected", "GitHub is not connected", nil)
		case errors.Is(err, ErrGitHubReauthRequired):
			writeError(w, http.StatusUnauthorized, "github_reauth_required", "GitHub reauthorization required", nil)
		case errors.Is(err, ErrGitHubRefreshFailed):
			writeError(w, http.StatusBadGateway, "github_refresh_failed", "GitHub token refresh failed", nil)
		case errors.Is(err, ErrGitHubOAuthMisconfigured):
			writeError(w, http.StatusBadGateway, "github_oauth_misconfigured", "GitHub OAuth is misconfigured", nil)
		case errors.Is(err, ErrGitHubOAuthBusy):
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "github_oauth_busy", "GitHub token refresh busy", nil)
		case errors.Is(err, ErrGitHubOAuthNotConfigured):
			writeError(w, http.StatusServiceUnavailable, "github_oauth_not_configured", "GitHub OAuth is not configured", nil)
		default:
			writeError(w, http.StatusServiceUnavailable, "github_token_unavailable", "GitHub token unavailable", nil)
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// The agent's credential helper targets the launch-time instance; never
	// hand it a token from another one. Empty binding fails closed.
	if bound := agentGitHubUserTokenAPIBase(agent); bound == "" || bound != tok.IssuerAPIBase || tok.IssuerAPIBase != s.normalizedAppAPIBase() {
		writeError(w, http.StatusConflict, "github_oauth_host_mismatch", "GitHub OAuth instance differs from the one this agent launched with", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"token":        tok.Token,
		"expires_at":   tok.ExpiresAt.UTC().Format(time.RFC3339),
		"token_type":   "user",
		"generation":   tok.Generation,
		"git_identity": tok.Identity,
	})
}

func agentGitHubUserTokenAPIBase(agent *store.Agent) string {
	if agent == nil || agent.AppliedConfig == nil {
		return ""
	}
	return agent.AppliedConfig.GitHubUserTokenAPIBase
}
