/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Shared GitHub connection state for the signed-in user. Backed by the Hub's
 * /api/v1/github-oauth endpoints (Task 3a). Components read the cached state,
 * call refresh() after actions, and listen for GITHUB_OAUTH_CHANGED_EVENT.
 */

import { apiFetch, parseApiError } from './api.js';
import { fullPageUrl, loadPage, stripBasePath } from './navigation.js';

export const GITHUB_OAUTH_STATUS_PATH = '/api/v1/github-oauth/status';
export const GITHUB_OAUTH_AUTHORIZE_PATH = '/api/v1/github-oauth/authorize';
export const GITHUB_OAUTH_DISCONNECT_PATH = '/api/v1/github-oauth';

/** Window event dispatched after the cached GitHub connection state changes. */
export const GITHUB_OAUTH_CHANGED_EVENT = 'scion:github-oauth-changed';

/** Connection states reported by GET /api/v1/github-oauth/status. */
export type GitHubOAuthStatusValue = 'unconnected' | 'connected' | 'revoking' | 'reauth_required';

/** GET /api/v1/github-oauth/status response (fields the web UI uses). */
export interface GitHubOAuthState {
  configured: boolean;
  experimentDisabled: boolean;
  status: GitHubOAuthStatusValue;
  connected: boolean;
  githubLogin?: string | undefined;
  displayName?: string | undefined;
  noreplyEmail?: string | undefined;
  statusReason?: string | undefined;
}

interface RawGitHubOAuthStatus {
  configured?: boolean;
  experiment_disabled?: boolean;
  status?: string;
  connected?: boolean;
  github_login?: string;
  display_name?: string;
  noreply_email?: string;
  status_reason?: string;
}

let cached: GitHubOAuthState | null = null;
let inflight: Promise<GitHubOAuthState> | null = null;

function normalize(raw: RawGitHubOAuthStatus): GitHubOAuthState {
  const status = (raw.status ?? 'unconnected') as GitHubOAuthStatusValue;
  return {
    configured: raw.configured === true,
    experimentDisabled: raw.experiment_disabled === true,
    status,
    connected: raw.connected === true && status === 'connected',
    githubLogin: raw.github_login || undefined,
    displayName: raw.display_name || undefined,
    noreplyEmail: raw.noreply_email || undefined,
    statusReason: raw.status_reason || undefined,
  };
}

function publish(state: GitHubOAuthState): void {
  cached = state;
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent(GITHUB_OAUTH_CHANGED_EVENT, { detail: state }));
  }
}

/** Returns the most recently fetched state, or null before the first refresh. */
export function getCachedGitHubOAuthState(): GitHubOAuthState | null {
  return cached;
}

/** Fetches the caller's connection state, de-duplicating concurrent calls. */
export async function refreshGitHubOAuthState(
  options: { fresh?: boolean } = {}
): Promise<GitHubOAuthState> {
  if (options.fresh && inflight) {
    // A read started before a change can publish stale state; let it settle first.
    await inflight.catch(() => undefined);
  } else if (inflight) {
    return inflight;
  }
  const request = fetchGitHubOAuthStatus();
  inflight = request;
  try {
    return await request;
  } finally {
    if (inflight === request) inflight = null;
  }
}

async function fetchGitHubOAuthStatus(): Promise<GitHubOAuthState> {
  const res = await apiFetch(GITHUB_OAUTH_STATUS_PATH);
  if (!res.ok) {
    const info = await parseApiError(res, 'Could not load GitHub connection status');
    throw new Error(info.message);
  }
  const state = normalize((await res.json()) as RawGitHubOAuthStatus);
  publish(state);
  return state;
}

/** Builds the browser URL that starts the OAuth connect flow and returns to returnTo. */
export function githubOAuthAuthorizeUrl(returnTo: string): string {
  const params = new URLSearchParams({ return_to: fullPageUrl(returnTo) });
  return `${GITHUB_OAUTH_AUTHORIZE_PATH}?${params.toString()}`;
}

/** Disconnects GitHub (revokes at GitHub) and refreshes the cached state. */
export async function disconnectGitHubOAuth(): Promise<GitHubOAuthState | null> {
  const res = await apiFetch(GITHUB_OAUTH_DISCONNECT_PATH, { method: 'DELETE' });
  if (!res.ok) {
    const info = await parseApiError(res, 'Could not disconnect GitHub');
    // A failed DELETE can still leave the grant revoking; refresh so the UI shows it.
    await refreshGitHubOAuthState({ fresh: true }).catch(() => undefined);
    throw new Error(info.message);
  }
  return refreshGitHubOAuthState({ fresh: true });
}

/** True when a GitHub-backed action can run without reconnecting first. */
export function isGitHubConnected(state: GitHubOAuthState | null | undefined): boolean {
  return state?.connected === true;
}

/** True while a disconnect is still revoking at GitHub; connect is refused until it finishes. */
export function isGitHubRevoking(state: GitHubOAuthState | null | undefined): boolean {
  return state?.status === 'revoking';
}

/**
 * True when a create flow must show the "Connect GitHub to continue" gate.
 * Unknown (not yet loaded) state and an unavailable Hub never gate.
 */
export function githubConnectGateRequired(state: GitHubOAuthState | null | undefined): boolean {
  return !!state && state.configured && !state.experimentDisabled && !state.connected;
}

/**
 * Starts the connect flow in the current page. The optional draft is saved to
 * sessionStorage under draftScope and restored by the page after the redirect.
 */
export function startGitHubOAuthConnect(draftScope?: string, draft?: unknown): void {
  if (draftScope !== undefined && draft !== undefined) saveGitHubOAuthDraft(draftScope, draft);
  const returnTo = stripBasePath(window.location.pathname) + window.location.search;
  loadPage(githubOAuthAuthorizeUrl(returnTo));
}

/** True when the user must reauthorize GitHub before GitHub-backed actions succeed. */
export function needsGitHubReauth(state: GitHubOAuthState | null | undefined): boolean {
  return state?.status === 'reauth_required';
}

/** sessionStorage key prefix for drafts that must survive the OAuth redirect. */
const DRAFT_KEY_PREFIX = 'scion:github-oauth-draft:';

/** Saves a JSON-serializable draft under scope so it can be restored after connecting GitHub. */
export function saveGitHubOAuthDraft<T>(scope: string, draft: T): void {
  try {
    sessionStorage.setItem(DRAFT_KEY_PREFIX + scope, JSON.stringify(draft));
  } catch {
    // Storage may be full or disabled; the draft is best-effort.
  }
}

/** Reads and clears a draft saved by saveGitHubOAuthDraft. Returns null when absent or invalid. */
export function takeGitHubOAuthDraft<T>(scope: string): T | null {
  try {
    const key = DRAFT_KEY_PREFIX + scope;
    const raw = sessionStorage.getItem(key);
    sessionStorage.removeItem(key);
    return raw === null ? null : (JSON.parse(raw) as T);
  } catch {
    return null;
  }
}

/** Query params the Hub appends to return_to when the OAuth callback fails. */
const CALLBACK_PARAM = 'github_oauth';
const CALLBACK_CODE_PARAM = 'github_oauth_code';

const CALLBACK_ERROR_MESSAGES: Record<string, string> = {
  github_denied: 'GitHub connection was cancelled.',
  github_account_in_use: 'That GitHub account is already connected to another Scion user.',
  github_account_mismatch:
    "The GitHub account doesn't match your existing connection. Reconnect with the same account, or disconnect first.",
  github_oauth_misconfigured:
    'GitHub sign-in is not configured correctly on this Hub. Contact your administrator.',
  github_oauth_not_configured: 'GitHub sign-in is not available on this Hub.',
  github_oauth_busy: 'GitHub sign-in is busy. Try again shortly.',
  github_disconnect_pending: 'Disconnect in progress, try again shortly.',
  github_revoke_pending: 'Disconnect in progress, try again shortly.',
  invalid_state: 'Sign-in expired. Start the connection again.',
  invalid_grant: 'GitHub rejected the sign-in. Try again.',
};

/** Maps a Hub OAuth error code to user-facing copy. Unknown codes get a generic message. */
export function githubOAuthErrorMessage(code: string): string {
  return CALLBACK_ERROR_MESSAGES[code] ?? 'Could not connect GitHub. Try again.';
}

/**
 * Returns the error code from a callback redirect query string, or null when the
 * query does not describe a failed GitHub OAuth callback.
 */
export function parseGitHubOAuthCallbackCode(search: string): string | null {
  const params = new URLSearchParams(search);
  if (params.get(CALLBACK_PARAM) !== 'error') return null;
  return params.get(CALLBACK_CODE_PARAM) || 'unknown';
}

/**
 * Reads a failed-callback redirect from the current URL, removes the callback
 * params without a reload, and returns the user-facing message (or null).
 */
export function takeGitHubOAuthCallbackError(): string | null {
  if (typeof window === 'undefined') return null;
  const url = new URL(window.location.href);
  const code = parseGitHubOAuthCallbackCode(url.search);
  if (code === null) return null;
  url.searchParams.delete(CALLBACK_PARAM);
  url.searchParams.delete(CALLBACK_CODE_PARAM);
  window.history.replaceState(window.history.state, '', url.pathname + url.search + url.hash);
  return githubOAuthErrorMessage(code);
}
