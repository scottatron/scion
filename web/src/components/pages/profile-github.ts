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
 * Profile GitHub connection page. Shows the caller's GitHub connection state
 * and offers connect, reconnect (after reauth_required) and disconnect.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { fullPageUrl } from '../../client/navigation.js';
import {
  disconnectGitHubOAuth,
  githubOAuthAuthorizeUrl,
  GITHUB_OAUTH_CHANGED_EVENT,
  getCachedGitHubOAuthState,
  isGitHubRevoking,
  needsGitHubReauth,
  refreshGitHubOAuthState,
  takeGitHubOAuthCallbackError,
  type GitHubOAuthState,
} from '../../client/github-oauth.js';

const PROFILE_GITHUB_PATH = '/profile/github';

@customElement('scion-page-profile-github')
export class ScionPageProfileGitHub extends LitElement {
  @state() private oauth: GitHubOAuthState | null = getCachedGitHubOAuthState();
  @state() private loading = true;
  @state() private busy = false;
  @state() private error: string | null = null;

  static override styles = css`
    :host {
      display: block;
      padding: 1.5rem;
      max-width: 40rem;
    }
    h1 {
      font-size: 1.5rem;
      margin: 0 0 1rem;
    }
    .card {
      border: 1px solid var(--scion-border, #d0d7de);
      border-radius: 0.5rem;
      padding: 1rem;
    }
    .reauth {
      color: var(--scion-warning-text, #92400e);
    }
    .error {
      color: var(--scion-error-text, #b91c1c);
      margin-top: 0.75rem;
    }
    a.button,
    button {
      display: inline-block;
      margin-top: 0.75rem;
      padding: 0.4rem 0.9rem;
      border-radius: 0.375rem;
      border: 1px solid var(--scion-border, #d0d7de);
      background: var(--scion-primary, #0969da);
      color: #fff;
      font: inherit;
      cursor: pointer;
      text-decoration: none;
    }
    button.secondary {
      background: transparent;
      color: inherit;
    }
    button:disabled {
      opacity: 0.6;
      cursor: default;
    }
  `;

  private onChanged = (event: Event): void => {
    this.oauth = (event as CustomEvent<GitHubOAuthState>).detail;
  };

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(GITHUB_OAUTH_CHANGED_EVENT, this.onChanged);
    void this.load();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(GITHUB_OAUTH_CHANGED_EVENT, this.onChanged);
  }

  private async load(): Promise<void> {
    const callbackError = takeGitHubOAuthCallbackError();
    if (callbackError) this.error = callbackError;
    try {
      this.oauth = await refreshGitHubOAuthState();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not load GitHub connection status';
    } finally {
      this.loading = false;
    }
  }

  private async disconnect(): Promise<void> {
    if (this.busy) return;
    this.busy = true;
    this.error = null;
    try {
      this.oauth = await disconnectGitHubOAuth();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Could not disconnect GitHub';
    } finally {
      this.busy = false;
    }
  }

  private renderStatus(): TemplateResult | typeof nothing {
    const oauth = this.oauth;
    if (!oauth) return nothing;
    if (oauth.experimentDisabled || !oauth.configured) {
      return html`<p>GitHub connection is not available on this Hub.</p>`;
    }
    if (oauth.connected) {
      return html`
        <p>Connected as <strong>${oauth.githubLogin ?? 'GitHub user'}</strong>.</p>
        <button
          class="secondary"
          ?disabled=${this.busy}
          @click=${(): void => void this.disconnect()}
        >
          Disconnect GitHub
        </button>
      `;
    }
    if (isGitHubRevoking(oauth)) {
      return html`<p>Disconnect in progress, try again shortly.</p>`;
    }
    if (needsGitHubReauth(oauth)) {
      return html`
        <p class="reauth">
          GitHub access expired or was revoked. Reconnect to continue using GitHub features.
        </p>
        <a class="button" href=${fullPageUrl(githubOAuthAuthorizeUrl(PROFILE_GITHUB_PATH))}
          >Reconnect GitHub</a
        >
      `;
    }
    return html`
      <p>GitHub is not connected. Connect it to create projects and agents that use GitHub.</p>
      <a class="button" href=${fullPageUrl(githubOAuthAuthorizeUrl(PROFILE_GITHUB_PATH))}
        >Connect GitHub</a
      >
    `;
  }

  override render(): TemplateResult {
    return html`
      <h1>GitHub</h1>
      <div class="card">
        ${this.loading ? html`<p>Loading…</p>` : this.renderStatus()}
        ${this.error ? html`<p class="error" role="alert">${this.error}</p>` : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-github': ScionPageProfileGitHub;
  }
}
