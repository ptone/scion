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
 * Private Hub connection review, return, activation, and access-check page
 * for the MCP client auth UX prototype (/prototype/mcp-auth/review).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import { MCP_AUTH_FIXTURE, mcpAuthPrototype, type McpAuthSnapshot } from './controller.js';
import './shared-banner.js';

@customElement('scion-page-mcp-auth-review')
export class ScionPageMcpAuthReview extends LitElement {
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

    .eyebrow {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--scion-text-muted);
    }

    h2 {
      margin: 0.25rem 0 0;
      font-size: 1.5rem;
      color: var(--scion-text);
    }

    h3 {
      margin: 0;
      font-size: 1.05rem;
      color: var(--scion-text);
    }

    p {
      margin: 0;
      font-size: 0.9rem;
      line-height: 1.55;
      color: var(--scion-text);
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: 0.85rem;
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg, 0.75rem);
      padding: 1.25rem 1.5rem;
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .kv-list {
      border-top: 1px solid var(--scion-border);
      border-bottom: 1px solid var(--scion-border);
    }

    .kv-row {
      display: flex;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.55rem 0;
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

    .callout {
      border-left: 3px solid var(--scion-primary);
      background: var(--scion-bg-subtle);
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      font-size: 0.85rem;
      color: var(--scion-text);
    }

    .callout-danger {
      border-left-color: var(--scion-error-text);
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      align-items: center;
    }

    .progress-row {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.5rem 0;
    }

    .steps {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      align-items: center;
      font-size: 0.8rem;
      color: var(--scion-text-muted);
    }

    .step {
      padding: 0.2rem 0.55rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .step.active {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }

    .step.done {
      border-color: var(--scion-success-text);
      color: var(--scion-success-text);
      font-weight: 600;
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
    return html`
      <div class="page" data-testid="mcp-auth-review-page" data-state=${s.state}>
        <scion-mcp-auth-prototype-banner></scion-mcp-auth-prototype-banner>

        ${s.viewerMode === 'other_participant'
          ? this.renderWrongUserView(s)
          : this.renderOwnerView(s)}
      </div>
    `;
  }

  private renderWrongUserView(s: McpAuthSnapshot): TemplateResult {
    return html`
      <div class="card" data-testid="mcp-auth-wrong-user-view">
        <span class="eyebrow">Private connection view</span>
        <h2>Intended account owner required</h2>
        <p>
          This connection request belongs to <strong>${MCP_AUTH_FIXTURE.ownerName}</strong>. Shared
          chat membership grants no account access.
        </p>
        <p class="muted">Status: <strong>${s.state === 'ready' ? 'Ready' : 'Pending'}</strong>.</p>
        <div class="actions">
          <sl-button variant="default" @click=${(): void => navigateTo(s.chatReturnPath)}>
            Back to chat
          </sl-button>
        </div>
      </div>
    `;
  }

  private renderOwnerView(s: McpAuthSnapshot): TemplateResult {
    const f = MCP_AUTH_FIXTURE;
    const stepIdx = this.stepIndex(s.state);

    return html`
      <div>
        <div class="eyebrow">Private connection view · visible to ${f.ownerName}</div>
        <h2>${this.headingForState(s.state)}</h2>
      </div>

      <div class="steps" aria-label="Authorization progress">
        <span class="step ${stepIdx === 0 ? 'active' : stepIdx > 0 ? 'done' : ''}">1. Review</span>
        <span>→</span>
        <span class="step ${stepIdx === 1 ? 'active' : stepIdx > 1 ? 'done' : ''}">2. Sign in</span>
        <span>→</span>
        <span class="step ${stepIdx === 2 ? 'active' : stepIdx > 2 ? 'done' : ''}">
          3. Activate agent
        </span>
        <span>→</span>
        <span class="step ${stepIdx === 3 ? 'active' : stepIdx > 3 ? 'done' : ''}">
          4. Verify access
        </span>
        <span>→</span>
        <span class="step ${stepIdx === 4 ? 'done' : ''}">5. Ready</span>
      </div>

      <div class="card">
        <div class="kv-list">
          <div class="kv-row">
            <span class="kv-key">Use with</span>
            <span class="kv-val">${f.agentName} · ${f.harnessLabel}</span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Service</span>
            <span class="kv-val">${f.serverName} · <code>${f.serverHost}</code></span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Sign-in destination</span>
            <span class="kv-val"><code>${f.signInHost}</code></span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Account</span>
            <span class="kv-val">${f.ownerName} (${f.ownerIdentity})</span>
          </div>
        </div>

        ${this.renderStatePanel(s)}
        ${s.lastRejection
          ? html`<div class="callout" data-testid="mcp-review-rejection-note">
              <strong>Ignored callback:</strong> ${s.lastRejection}
            </div>`
          : nothing}
      </div>
    `;
  }

  private renderStatePanel(s: McpAuthSnapshot): TemplateResult {
    const f = MCP_AUTH_FIXTURE;
    const returnHref =
      s.entrySource === 'template' ? '/prototype/mcp-auth/template' : s.chatReturnPath;
    const returnLabel = s.entrySource === 'template' ? 'Back to template' : 'Back to chat';

    switch (s.state) {
      case 'needs_authorization':
      case 'reviewing':
        return html`
          <div>
            <h3>Requested access</h3>
            <ul class="scope-list">
              ${f.requestedScopes.map((sc) => html`<li>${sc}</li>`)}
            </ul>
          </div>
          <div class="callout">
            You’ll continue to the service’s authorization page (<code>${f.signInHost}</code>) to
            choose an account and review access. No password is entered in Scion.
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-continue-consent-btn"
              @click=${(): void => {
                if (s.state === 'needs_authorization') {
                  mcpAuthPrototype.openReview(s.entrySource);
                }
                mcpAuthPrototype.startConsent();
                navigateTo('/prototype/mcp-auth/provider');
              }}
            >
              Continue to sign in
              <sl-icon slot="suffix" name="box-arrow-up-right"></sl-icon>
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-cancel-btn"
              @click=${(): void => {
                if (s.state === 'needs_authorization') {
                  mcpAuthPrototype.openReview(s.entrySource);
                }
                mcpAuthPrototype.cancelConsent();
              }}
            >
              Cancel
            </sl-button>
            <sl-button variant="text" @click=${(): void => navigateTo(returnHref)}>
              ${returnLabel}
            </sl-button>
          </div>
        `;

      case 'awaiting_consent':
        return html`
          <div class="progress-row">
            <sl-spinner></sl-spinner>
            <div>
              <h3>Waiting for you to finish signing in…</h3>
              <p class="muted">Complete authorization on <code>${f.signInHost}</code>.</p>
            </div>
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-open-provider-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/provider')}
            >
              Open sign-in page
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-cancel-awaiting-btn"
              @click=${(): void => {
                mcpAuthPrototype.cancelConsent();
              }}
            >
              Cancel
            </sl-button>
          </div>
        `;

      case 'cancelled':
      case 'expired':
        return html`
          <div class="callout">
            <strong>
              ${s.state === 'cancelled' ? 'Sign-in cancelled.' : 'Sign-in expired.'}
            </strong>
            Start a new sign-in to continue. Your agent can keep working on other tasks.
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-retry-btn"
              @click=${(): void => {
                mcpAuthPrototype.retryAuthorization();
              }}
            >
              Try again
            </sl-button>
            <sl-button variant="text" @click=${(): void => navigateTo(returnHref)}>
              ${returnLabel}
            </sl-button>
          </div>
        `;

      case 'connected_activation_needed':
        return html`
          <div>
            <sl-badge variant="success" pill>Account connected</sl-badge>
          </div>
          <h3>
            ${s.activationMode === 'restart'
              ? `Restart ${f.agentName} to apply this connection`
              : `Reconnect to apply this connection`}
          </h3>
          <p>Your account is connected. This agent hasn’t verified access yet.</p>

          ${s.activationMode === 'restart'
            ? html`
                <div class="callout callout-danger" data-testid="mcp-restart-impact-box">
                  <strong>Affected session:</strong>
                  <code>${f.agentName}</code> (${f.harnessLabel}). Restarting interrupts any
                  in-flight tool turn.
                </div>
                <sl-checkbox
                  ?checked=${s.restartConfirmed}
                  data-testid="mcp-restart-confirm-checkbox"
                  @sl-change=${(e: Event): void => {
                    const target = e.target as HTMLInputElement;
                    mcpAuthPrototype.setRestartConfirmed(Boolean(target.checked));
                  }}
                >
                  I understand this will restart ${f.agentName} to apply the connection.
                </sl-checkbox>
              `
            : html`
                <p class="muted">
                  Reconnect refreshes the MCP client without restarting the agent session.
                </p>
              `}

          <div class="actions">
            <sl-button
              variant="primary"
              ?disabled=${s.activationMode === 'restart' && !s.restartConfirmed}
              data-testid="mcp-review-activate-btn"
              @click=${(): void => {
                mcpAuthPrototype.startActivation();
              }}
            >
              ${s.activationMode === 'restart' ? 'Restart agent' : 'Reconnect MCP'}
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-postpone-btn"
              @click=${(): void => navigateTo(returnHref)}
            >
              Do this later
            </sl-button>
          </div>
          <p class="muted">
            The pending request stays available. Connecting an account does not automatically rerun
            an action.
          </p>
        `;

      case 'activating':
        return html`
          <div class="progress-row" data-testid="mcp-review-activating">
            <sl-spinner></sl-spinner>
            <div>
              <h3>
                ${s.activationMode === 'restart'
                  ? `Restarting ${f.agentName}…`
                  : `Reconnecting MCP client for ${f.agentName}…`}
              </h3>
              <p class="muted">Applying your connection; access check runs next.</p>
            </div>
          </div>
        `;

      case 'checking_access':
        return html`
          <div class="progress-row" data-testid="mcp-review-checking-access">
            <sl-spinner></sl-spinner>
            <div>
              <h3>Verifying authenticated access…</h3>
              <p class="muted">Checking read-only access to <code>${f.serverHost}</code>.</p>
            </div>
          </div>
        `;

      case 'activation_failed':
        return html`
          <div class="callout callout-danger" data-testid="mcp-review-activation-failed">
            <strong>Activation failed.</strong> Your account remains connected, but ${f.agentName}
            could not apply the connection.
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              ?disabled=${s.activationMode === 'restart' && !s.restartConfirmed}
              data-testid="mcp-review-retry-activation-btn"
              @click=${(): void => {
                mcpAuthPrototype.startActivation();
              }}
            >
              Retry activation
            </sl-button>
            <sl-button variant="default" @click=${(): void => navigateTo(returnHref)}>
              ${returnLabel}
            </sl-button>
          </div>
        `;

      case 'access_failed':
        return html`
          <div>
            <sl-badge variant="danger" pill>Account connected · Access check failed</sl-badge>
          </div>
          <div class="callout callout-danger" data-testid="mcp-review-access-failed">
            <strong>Access check failed.</strong> Your account is connected, but the read-only check
            to <code>${f.serverHost}</code> failed.
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-retry-access-btn"
              @click=${(): void => {
                mcpAuthPrototype.retryAccessCheck();
              }}
            >
              Retry access check
            </sl-button>
            <sl-button variant="default" @click=${(): void => navigateTo(returnHref)}>
              ${returnLabel}
            </sl-button>
          </div>
        `;

      case 'ready':
        return html`
          <div>
            <sl-badge variant="success" pill>Ready</sl-badge>
          </div>
          <h3>${f.serverName} is ready for ${f.agentName}</h3>
          <p>
            The agent successfully checked access to the MCP server. Return to chat to continue your
            request.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-return-to-chat-btn"
              @click=${(): void => navigateTo(returnHref)}
            >
              ${s.entrySource === 'template' ? 'Return to template' : 'Return to chat'}
            </sl-button>
          </div>
        `;
    }
  }

  private headingForState(state: McpAuthSnapshot['state']): string {
    switch (state) {
      case 'needs_authorization':
      case 'reviewing':
      case 'awaiting_consent':
        return `Connect your ${MCP_AUTH_FIXTURE.serverName} account`;
      case 'cancelled':
        return 'Connection cancelled';
      case 'expired':
        return 'Sign-in expired';
      case 'connected_activation_needed':
      case 'activating':
      case 'activation_failed':
        return `One more step for ${MCP_AUTH_FIXTURE.agentName}`;
      case 'checking_access':
      case 'access_failed':
        return 'Verify authenticated access';
      case 'ready':
        return `${MCP_AUTH_FIXTURE.serverName} is ready`;
    }
  }

  private stepIndex(state: McpAuthSnapshot['state']): number {
    switch (state) {
      case 'needs_authorization':
      case 'reviewing':
      case 'cancelled':
      case 'expired':
        return 0;
      case 'awaiting_consent':
        return 1;
      case 'connected_activation_needed':
      case 'activating':
      case 'activation_failed':
        return 2;
      case 'checking_access':
      case 'access_failed':
        return 3;
      case 'ready':
        return 4;
    }
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-mcp-auth-review': ScionPageMcpAuthReview;
  }
}
