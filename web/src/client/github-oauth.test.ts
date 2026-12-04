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

import { describe, it, expect, vi, beforeEach } from 'vitest';

const apiFetchMock = vi.fn();
vi.mock('./api.js', () => ({
  apiFetch: (...args: unknown[]): unknown => apiFetchMock(...args),
  parseApiError: (_res: Response, fallback: string): Promise<{ code: string; message: string }> =>
    Promise.resolve({ code: 'x', message: fallback }),
}));

import {
  GITHUB_OAUTH_STATUS_PATH,
  githubConnectGateRequired,
  githubOAuthAuthorizeUrl,
  isGitHubConnected,
  needsGitHubReauth,
  refreshGitHubOAuthState,
  saveGitHubOAuthDraft,
  takeGitHubOAuthDraft,
} from './github-oauth.js';

function jsonResponse(body: unknown, ok = true): Response {
  return { ok, json: () => Promise.resolve(body) } as unknown as Response;
}

describe('github-oauth state', () => {
  beforeEach(() => {
    apiFetchMock.mockReset();
  });

  it('normalizes the status response and fetches the status endpoint', async () => {
    apiFetchMock.mockResolvedValue(
      jsonResponse({
        configured: true,
        status: 'reauth_required',
        connected: true,
        github_login: 'octo',
      })
    );
    const state = await refreshGitHubOAuthState();
    expect(apiFetchMock).toHaveBeenCalledWith(GITHUB_OAUTH_STATUS_PATH);
    expect(state.githubLogin).toBe('octo');
    expect(needsGitHubReauth(state)).toBe(true);
    // reauth_required is not usable even if a stale connected flag is present.
    expect(isGitHubConnected(state)).toBe(false);
  });

  it('treats only a connected status as usable', () => {
    expect(
      isGitHubConnected({
        configured: true,
        experimentDisabled: false,
        status: 'connected',
        connected: true,
      })
    ).toBe(true);
    expect(
      isGitHubConnected({
        configured: true,
        experimentDisabled: false,
        status: 'unconnected',
        connected: false,
      })
    ).toBe(false);
    expect(isGitHubConnected(null)).toBe(false);
  });

  it('url-encodes the return path in the authorize URL', () => {
    expect(githubOAuthAuthorizeUrl('/projects/new?x=1&y=2')).toBe(
      '/api/v1/github-oauth/authorize?return_to=%2Fprojects%2Fnew%3Fx%3D1%26y%3D2'
    );
  });

  it('round-trips a draft through sessionStorage and clears it on take', () => {
    saveGitHubOAuthDraft('project-create', { name: 'demo' });
    expect(takeGitHubOAuthDraft<{ name: string }>('project-create')).toEqual({ name: 'demo' });
    expect(takeGitHubOAuthDraft('project-create')).toBeNull();
  });

  it('gates create flows only when Hub OAuth is configured and the user is not connected', () => {
    const base = {
      configured: true,
      experimentDisabled: false,
      status: 'unconnected' as const,
      connected: false,
    };
    expect(githubConnectGateRequired(base)).toBe(true);
    expect(githubConnectGateRequired({ ...base, status: 'reauth_required' })).toBe(true);
    expect(githubConnectGateRequired({ ...base, connected: true, status: 'connected' })).toBe(
      false
    );
    expect(githubConnectGateRequired({ ...base, configured: false })).toBe(false);
    expect(githubConnectGateRequired({ ...base, experimentDisabled: true })).toBe(false);
    expect(githubConnectGateRequired(null)).toBe(false);
  });
});
