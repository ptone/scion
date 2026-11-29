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
 * System-owned MCP connection request card rendered inside native web chat for
 * the MCP client auth UX prototype.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import { MCP_AUTH_FIXTURE, mcpAuthPrototype, type McpAuthSnapshot } from './controller.js';
import './shared-banner.js';

@customElement('scion-mcp-auth-chat-card')
export class ScionMcpAuthChatCard extends LitElement {
  @property({ type: String })
  chatPath = '';

  @state()
  private snapshot: McpAuthSnapshot = mcpAuthPrototype.getSnapshot();

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
      margin: 0.75rem 1rem 1rem;
      max-width: 44rem;
    }

    .stack {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1rem 1.25rem;
      color: var(--scion-text);
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
    }

    .card-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .system-label {
      font-size: 0.75rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }

    h3 {
      margin: 0;
      font-size: 1rem;
      line-height: 1.35;
      color: var(--scion-text);
    }

    p {
      margin: 0;
      font-size: 0.875rem;
      line-height: 1.5;
      color: var(--scion-text);
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: 0.8125rem;
    }

    .kv-list {
      border-top: 1px solid var(--scion-border);
      border-bottom: 1px solid var(--scion-border);
      margin: 0.25rem 0;
    }

    .kv-row {
      display: flex;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.45rem 0;
      font-size: 0.875rem;
      border-bottom: 1px solid var(--scion-border);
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

    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-top: 0.25rem;
    }

    .continued-bubble {
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.75rem 1rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .continued-meta {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
    }

    .rejection-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm, 0.25rem);
      padding: 0.5rem 0.75rem;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.chatPath) {
      mcpAuthPrototype.setChatReturnPath(this.chatPath);
    }
    this.snapshot = mcpAuthPrototype.getSnapshot();
    this.unsubscribe = mcpAuthPrototype.subscribe(() => {
      this.snapshot = mcpAuthPrototype.getSnapshot();
    });
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('chatPath') && this.chatPath) {
      mcpAuthPrototype.setChatReturnPath(this.chatPath);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.unsubscribe?.();
    this.unsubscribe = null;
  }

  override render(): TemplateResult {
    const s = this.snapshot;
    return html`
      <div class="stack" data-testid="mcp-auth-chat-prototype">
        <scion-mcp-auth-prototype-banner></scion-mcp-auth-prototype-banner>
        ${s.viewerMode === 'other_participant'
          ? this.renderOtherParticipantCard(s)
          : this.renderOwnerCard(s)}
        ${s.continued ? this.renderContinuedBubble() : nothing}
      </div>
    `;
  }

  private renderOtherParticipantCard(s: McpAuthSnapshot): TemplateResult {
    const isReady = s.state === 'ready';
    return html`
      <section class="card" data-testid="mcp-auth-chat-card-other">
        <div class="card-header">
          <sl-badge variant=${isReady ? 'success' : 'neutral'} pill>
            ${isReady ? 'Ready' : 'Connection pending'}
          </sl-badge>
          <span class="system-label">System connection card · Viewing as Sam</span>
        </div>
        <h3>
          ${isReady
            ? `${MCP_AUTH_FIXTURE.serverName} is ready for ${MCP_AUTH_FIXTURE.agentName}`
            : `Waiting for ${MCP_AUTH_FIXTURE.ownerName} to connect ${MCP_AUTH_FIXTURE.serverName}`}
        </h3>
        <p class="muted">
          ${isReady
            ? 'Only readiness is shared in this conversation. Account details stay in the account owner’s private view.'
            : 'Only the intended account owner can review or authorize this connection. Other chat participants see a neutral pending status without actionable controls.'}
        </p>
      </section>
    `;
  }

  private renderOwnerCard(s: McpAuthSnapshot): TemplateResult {
    return html`
      <section class="card" data-testid="mcp-auth-chat-card" data-state=${s.state}>
        <div class="card-header">
          ${this.renderStateBadge(s.state)}
          <span class="system-label">System connection card · Outside model conversation</span>
        </div>

        ${this.renderStateBody(s)}
        ${s.lastRejection
          ? html`<div class="rejection-note" data-testid="mcp-auth-rejection-note">
              <strong>Ignored callback:</strong> ${s.lastRejection}
            </div>`
          : nothing}
      </section>
    `;
  }

  private renderStateBadge(state: McpAuthSnapshot['state']): TemplateResult {
    switch (state) {
      case 'needs_authorization':
        return html`<sl-badge variant="warning" pill>Connection needed</sl-badge>`;
      case 'reviewing':
        return html`<sl-badge variant="primary" pill>Reviewing connection</sl-badge>`;
      case 'awaiting_consent':
        return html`<sl-badge variant="primary" pill>Waiting for consent</sl-badge>`;
      case 'cancelled':
        return html`<sl-badge variant="neutral" pill>Consent cancelled</sl-badge>`;
      case 'expired':
        return html`<sl-badge variant="warning" pill>Sign-in expired</sl-badge>`;
      case 'connected_activation_needed':
        return html`<sl-badge variant="warning" pill>Connected · Activation needed</sl-badge>`;
      case 'activating':
        return html`<sl-badge variant="primary" pill>Activating…</sl-badge>`;
      case 'checking_access':
        return html`<sl-badge variant="primary" pill>Checking access…</sl-badge>`;
      case 'activation_failed':
        return html`<sl-badge variant="danger" pill>Activation failed</sl-badge>`;
      case 'access_failed':
        return html`<sl-badge variant="danger" pill
          >Account connected · Access check failed</sl-badge
        >`;
      case 'ready':
        return html`<sl-badge variant="success" pill>Ready</sl-badge>`;
    }
  }

  private renderStateBody(s: McpAuthSnapshot): TemplateResult {
    const f = MCP_AUTH_FIXTURE;
    switch (s.state) {
      case 'needs_authorization':
        return html`
          <h3>Connect ${f.serverName} to ${f.agentName}</h3>
          <p>This agent needs your permission to access the configured MCP server.</p>
          <div class="kv-list">
            <div class="kv-row">
              <span class="kv-key">Server</span>
              <span class="kv-val">${f.serverName} (${f.serverHost})</span>
            </div>
            <div class="kv-row">
              <span class="kv-key">Requested by</span>
              <span class="kv-val">${f.agentName} · ${f.harnessLabel}</span>
            </div>
          </div>
          <p class="muted">
            Review the connection in your private Hub view. Your sign-in stays outside this
            conversation — no token or login command is pasted in chat.
          </p>
          ${s.postponed
            ? html`<p class="muted">
                Postponed — this connection request remains available whenever you’re ready.
              </p>`
            : nothing}
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-chat-review-btn"
              @click=${(): void => {
                mcpAuthPrototype.openReview('chat');
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              Review connection
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-chat-not-now-btn"
              @click=${(): void => mcpAuthPrototype.postponeFromChat()}
            >
              Not now
            </sl-button>
          </div>
        `;

      case 'reviewing':
      case 'awaiting_consent':
        return html`
          <h3>
            ${s.state === 'reviewing'
              ? `Reviewing ${f.serverName} for ${f.agentName}`
              : `Waiting for simulated consent (${s.activeAttemptId})`}
          </h3>
          <p class="muted">
            Finish reviewing and consenting in the private Hub view. This conversation never
            receives callbacks or tokens.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-chat-resume-review-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/review')}
            >
              Open private review view
            </sl-button>
          </div>
        `;

      case 'cancelled':
      case 'expired':
        return html`
          <h3>${f.serverName} hasn’t been connected</h3>
          <p>
            ${s.state === 'cancelled'
              ? 'Simulated consent was cancelled. Your agent can keep working on other tasks.'
              : 'The simulated sign-in attempt expired. Start a fresh attempt to continue.'}
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-chat-retry-btn"
              @click=${(): void => {
                mcpAuthPrototype.retryAuthorization();
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              Try again
            </sl-button>
          </div>
        `;

      case 'connected_activation_needed':
        return html`
          <h3>Account connected — activation needed for ${f.agentName}</h3>
          <p>
            Your fictional account is connected, but ${f.agentName} hasn’t verified MCP access yet.
            Consent alone does not mark the agent ready.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-chat-open-activation-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/review')}
            >
              ${s.activationMode === 'restart'
                ? 'Review restart & activate'
                : 'Reconnect MCP & verify'}
            </sl-button>
          </div>
        `;

      case 'activating':
      case 'checking_access':
        return html`
          <h3>
            ${s.state === 'activating'
              ? `Activating ${f.serverName} for ${f.agentName}…`
              : `Checking authenticated access to ${f.serverName}…`}
          </h3>
          <p class="muted">Simulated step in progress. No real agent process is modified.</p>
        `;

      case 'activation_failed':
      case 'access_failed':
        return html`
          <h3>
            ${s.state === 'activation_failed'
              ? `Could not activate ${f.serverName} for ${f.agentName}`
              : `Account connected, but access check failed`}
          </h3>
          <p>
            ${s.state === 'activation_failed'
              ? 'The simulated reconnect/restart did not complete. Your account connection is still saved; retry activation from the private view.'
              : 'Simulated consent succeeded, but the harmless read-only MCP access check failed. Readiness is withheld until access succeeds.'}
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-chat-fix-failure-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/review')}
            >
              Open private view to retry
            </sl-button>
          </div>
        `;

      case 'ready':
        return html`
          <h3>${f.serverName} is ready for ${f.agentName}</h3>
          <p>
            The agent successfully completed a simulated authenticated access check. Only readiness
            is shared in this conversation; account details stay in your private view.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              ?disabled=${s.continued}
              data-testid="mcp-chat-continue-btn"
              @click=${(): void => {
                mcpAuthPrototype.continueRequest();
              }}
            >
              ${s.continued ? 'Request continued (simulated)' : 'Continue request'}
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-chat-manage-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/review')}
            >
              Manage connection
            </sl-button>
          </div>
        `;
    }
  }

  private renderContinuedBubble(): TemplateResult {
    return html`
      <div class="continued-bubble" data-testid="mcp-chat-continued-bubble">
        <div class="continued-meta">
          <strong>${MCP_AUTH_FIXTURE.ownerName}</strong>
          <sl-badge variant="neutral" pill>Simulated — no real agent task resumed</sl-badge>
        </div>
        <p>Continue with the pull request summary.</p>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-mcp-auth-chat-card': ScionMcpAuthChatCard;
  }
}
