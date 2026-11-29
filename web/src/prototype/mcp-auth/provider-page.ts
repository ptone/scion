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
 * Generic simulated authorization service view (/prototype/mcp-auth/provider).
 *
 * Explicitly labeled as a generic simulation — NOT a real provider login or
 * credential form. No passwords, secrets, or real OAuth redirects.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import { MCP_AUTH_FIXTURE, mcpAuthPrototype, type McpAuthSnapshot } from './controller.js';
import './shared-banner.js';

@customElement('scion-page-mcp-auth-provider')
export class ScionPageMcpAuthProvider extends LitElement {
  @state()
  private snapshot: McpAuthSnapshot = mcpAuthPrototype.getSnapshot();

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .page {
      max-width: 46rem;
      margin: 0 auto;
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .provider-card {
      background: var(--scion-surface);
      border: 2px dashed var(--scion-border);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.5rem;
      display: flex;
      flex-direction: column;
      gap: 1rem;
    }

    .provider-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .domain {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    h2 {
      margin: 0;
      font-size: 1.35rem;
      color: var(--scion-text);
    }

    p {
      margin: 0;
      font-size: 0.9rem;
      line-height: 1.5;
      color: var(--scion-text);
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: 0.85rem;
    }

    .kv-list {
      border-top: 1px solid var(--scion-border);
      border-bottom: 1px solid var(--scion-border);
    }

    .kv-row {
      display: flex;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.5rem 0;
      border-bottom: 1px solid var(--scion-border);
      font-size: 0.875rem;
    }

    .kv-row:last-child {
      border-bottom: none;
    }

    .kv-key {
      color: var(--scion-text-muted);
    }

    .kv-val {
      font-weight: 600;
      text-align: right;
    }

    .scope-list {
      margin: 0;
      padding-left: 1.25rem;
      font-size: 0.875rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .callout {
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm, 0.25rem);
      padding: 0.75rem 1rem;
      font-size: 0.85rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.snapshot = mcpAuthPrototype.getSnapshot();
    this.unsubscribe = mcpAuthPrototype.subscribe(() => {
      this.snapshot = mcpAuthPrototype.getSnapshot();
    });
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.unsubscribe?.();
    this.unsubscribe = null;
  }

  override render(): TemplateResult {
    const s = this.snapshot;
    const f = MCP_AUTH_FIXTURE;
    const canAct = s.state === 'awaiting_consent' && Boolean(s.activeAttemptId);

    return html`
      <div class="page" data-testid="mcp-auth-provider-page" data-state=${s.state}>
        <scion-mcp-auth-prototype-banner></scion-mcp-auth-prototype-banner>

        <section class="provider-card">
          <div class="provider-header">
            <sl-badge variant="warning" pill
              >Simulated Authorization Service · Generic Mock</sl-badge
            >
            <span class="domain">https://${f.signInHost}/authorize (simulated)</span>
          </div>

          <h2>Authorize ${f.serverName}?</h2>
          <p class="muted">
            This is a generic simulated consent screen for UX review only. It is not a real provider
            login page and accepts no passwords, tokens, or credentials.
          </p>

          <div class="kv-list">
            <div class="kv-row">
              <span class="kv-key">Fictional account</span>
              <span class="kv-val">${f.ownerName} (${f.ownerIdentity})</span>
            </div>
            <div class="kv-row">
              <span class="kv-key">Target MCP server</span>
              <span class="kv-val"><code>${f.serverHost}</code></span>
            </div>
            <div class="kv-row">
              <span class="kv-key">Attempt ID</span>
              <span class="kv-val"><code>${s.activeAttemptId ?? 'none'}</code></span>
            </div>
          </div>

          <div>
            <strong>Simulated permissions requested:</strong>
            <ul class="scope-list">
              ${f.requestedScopes.map((sc) => html`<li>${sc}</li>`)}
            </ul>
          </div>

          ${!canAct
            ? html`
                <div class="callout">
                  No active <code>awaiting_consent</code> attempt (current state:
                  <code>${s.state}</code>). Return to the private Hub review view to start or retry
                  an attempt.
                </div>
              `
            : nothing}

          <div class="actions">
            <sl-button
              variant="primary"
              ?disabled=${!canAct}
              data-testid="mcp-provider-approve-btn"
              @click=${(): void => {
                if (!s.activeAttemptId) return;
                mcpAuthPrototype.completeConsent(s.activeAttemptId);
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              Approve simulated consent
            </sl-button>
            <sl-button
              variant="default"
              ?disabled=${!canAct}
              data-testid="mcp-provider-cancel-btn"
              @click=${(): void => {
                mcpAuthPrototype.cancelConsent(s.activeAttemptId ?? undefined);
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              Cancel / Deny
            </sl-button>
            <sl-button
              variant="default"
              ?disabled=${!canAct}
              data-testid="mcp-provider-expire-btn"
              @click=${(): void => {
                mcpAuthPrototype.expireConsent(s.activeAttemptId ?? undefined);
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              Simulate expired sign-in
            </sl-button>
            <sl-button
              variant="text"
              @click=${(): void => navigateTo('/prototype/mcp-auth/review')}
            >
              Return to Hub review
            </sl-button>
          </div>
        </section>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-mcp-auth-provider': ScionPageMcpAuthProvider;
  }
}
