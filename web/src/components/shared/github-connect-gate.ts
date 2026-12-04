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

import { css, html, type TemplateResult } from 'lit';

/** Inline gate shown in create flows until the user has connected GitHub. */
export function renderGitHubConnectGate(onConnect: () => void, revoking = false): TemplateResult {
  if (revoking) {
    return html`
      <div class="github-connect-gate" role="alert">
        <strong>Disconnect in progress, try again shortly</strong>
        <p>GitHub is still disconnecting. You can connect again once it finishes.</p>
      </div>
    `;
  }
  return html`
    <div class="github-connect-gate" role="alert">
      <strong>Connect GitHub to continue</strong>
      <p>
        Creating this resource needs a connected GitHub account. Your form is saved and restored
        after you connect.
      </p>
      <button type="button" class="github-connect-gate-button" @click=${onConnect}>
        Connect GitHub
      </button>
    </div>
  `;
}

export const githubConnectGateStyles = css`
  .github-connect-gate {
    border: 1px solid var(--scion-warning-border, #fcd34d);
    background: var(--scion-warning-bg, #fff8c5);
    border-radius: var(--scion-radius-md);
    padding: 0.75rem 1rem;
    margin-bottom: 1rem;
  }
  .github-connect-gate p {
    margin: 0.25rem 0 0.5rem;
  }
  .github-connect-gate-button {
    padding: 0.35rem 0.8rem;
    border-radius: var(--scion-radius-sm);
    border: 1px solid var(--scion-border, #d0d7de);
    background: var(--scion-primary, #0969da);
    color: var(--scion-primary-text);
    cursor: pointer;
    font: inherit;
  }
`;
