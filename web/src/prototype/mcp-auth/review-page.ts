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
      max-width: 52rem;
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

    .log-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.35rem;
      font-family: var(--scion-font-mono);
      font-size: 0.78rem;
    }

    .log-item {
      padding: 0.35rem 0.5rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle);
    }

    .log-rejected {
      border-left: 3px solid var(--scion-warning-text);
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
        <span class="eyebrow">Private connection view · Access restricted (illustrative)</span>
        <h2>Intended account owner required</h2>
        <p>
          This connection request belongs to <strong>${MCP_AUTH_FIXTURE.ownerName}</strong>. You are
          currently previewing as <strong>${MCP_AUTH_FIXTURE.teammateName}</strong>
          (${MCP_AUTH_FIXTURE.teammateIdentity}). Shared chat membership grants no account access
          and shows no actionable controls.
        </p>
        <p class="muted">
          Status: <strong>${s.state === 'ready' ? 'Ready' : 'Pending'}</strong>. Viewer mode is an
          illustrative presentation scenario, not a tested authorization mechanism.
        </p>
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
        <div class="eyebrow">
          Private connection view · visible to ${f.ownerName} (${f.ownerIdentity})
        </div>
        <h2>${this.headingForState(s.state)}</h2>
      </div>

      <div class="steps" aria-label="Authorization progress">
        <span class="step ${stepIdx === 0 ? 'active' : stepIdx > 0 ? 'done' : ''}">1. Review</span>
        <span>→</span>
        <span class="step ${stepIdx === 1 ? 'active' : stepIdx > 1 ? 'done' : ''}">
          2. Simulated consent
        </span>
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
            <span class="kv-key">MCP server (fictional)</span>
            <span class="kv-val">${f.serverName} · <code>${f.serverHost}</code></span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Sign-in destination (simulated)</span>
            <span class="kv-val"><code>${f.signInHost}</code></span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Fictional account</span>
            <span class="kv-val">${f.ownerName} (${f.ownerIdentity})</span>
          </div>
          <div class="kv-row">
            <span class="kv-key">Active attempt</span>
            <span class="kv-val"><code>${s.activeAttemptId ?? 'none'}</code></span>
          </div>
        </div>

        ${this.renderStatePanel(s)}
        ${s.lastRejection
          ? html`<div class="callout" data-testid="mcp-review-rejection-note">
              <strong>Rejected late/duplicate completion:</strong> ${s.lastRejection}
            </div>`
          : nothing}
      </div>

      <sl-details summary="Prototype attempt & transition log (${s.eventLog.length})">
        <ul class="log-list" data-testid="mcp-prototype-log">
          ${s.eventLog
            .slice()
            .reverse()
            .map(
              (entry) => html`
                <li class="log-item ${entry.kind === 'rejected' ? 'log-rejected' : ''}">
                  [${entry.at}] [${entry.kind}]${entry.attemptId ? ` [${entry.attemptId}]` : ''}
                  ${entry.summary}
                </li>
              `
            )}
        </ul>
      </sl-details>
    `;
  }

  private renderStatePanel(s: McpAuthSnapshot): TemplateResult {
    const f = MCP_AUTH_FIXTURE;
    const returnHref =
      s.entrySource === 'template' ? '/prototype/mcp-auth/template' : s.chatReturnPath;
    const returnLabel = s.entrySource === 'template' ? 'Back to template setup' : 'Back to chat';

    switch (s.state) {
      case 'needs_authorization':
      case 'reviewing':
        return html`
          <div>
            <h3>Requested permissions (simulated)</h3>
            <ul class="scope-list">
              ${f.requestedScopes.map((sc) => html`<li>${sc}</li>`)}
            </ul>
          </div>
          <div class="callout">
            You’ll continue to a generic <strong>simulated authorization service</strong>
            (<code>${f.signInHost}</code>) to approve, cancel, or expire this mock attempt. No real
            credentials or passwords are entered here.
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
              Continue to simulated sign-in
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
              <h3>Waiting for simulated consent (${s.activeAttemptId})</h3>
              <p class="muted">
                Complete or cancel the attempt on the simulated authorization service page.
              </p>
            </div>
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-open-provider-btn"
              @click=${(): void => navigateTo('/prototype/mcp-auth/provider')}
            >
              Open simulated consent view
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-expire-btn"
              @click=${(): void => {
                mcpAuthPrototype.expireConsent();
              }}
            >
              Simulate expiry
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-cancel-awaiting-btn"
              @click=${(): void => {
                mcpAuthPrototype.cancelConsent();
              }}
            >
              Cancel attempt
            </sl-button>
          </div>
        `;

      case 'cancelled':
      case 'expired':
        return html`
          <div class="callout">
            <strong>
              ${s.state === 'cancelled'
                ? 'Simulated consent cancelled.'
                : 'Simulated sign-in expired.'}
            </strong>
            Attempt <code>${s.lastInvalidatedAttemptId}</code> has been invalidated — any late or
            duplicate return for that attempt will be rejected. Start a fresh attempt to try again.
          </div>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-retry-btn"
              @click=${(): void => {
                mcpAuthPrototype.retryAuthorization();
              }}
            >
              Try again (fresh attempt)
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-test-stale-btn"
              @click=${(): void => {
                mcpAuthPrototype.simulateLateOrDuplicateReturn(
                  s.lastInvalidatedAttemptId ?? undefined
                );
              }}
            >
              Test late return for ${s.lastInvalidatedAttemptId ?? 'old attempt'}
            </sl-button>
            <sl-button variant="text" @click=${(): void => navigateTo(returnHref)}>
              ${returnLabel}
            </sl-button>
          </div>
        `;

      case 'connected_activation_needed':
        return html`
          <div>
            <sl-badge variant="success" pill>Account connected (simulated return)</sl-badge>
          </div>
          <h3>
            ${s.activationMode === 'restart'
              ? `Restart ${f.agentName} to apply this connection`
              : `Reconnect MCP to apply this connection`}
          </h3>
          <p>
            Your fictional account (<strong>${f.ownerIdentity}</strong>) is connected, but
            <strong>${f.agentName}</strong> is <strong>not ready yet</strong>. Scion must apply the
            connection and verify authenticated access before marking the request Ready.
          </p>

          ${s.activationMode === 'restart'
            ? html`
                <div class="callout callout-danger" data-testid="mcp-restart-impact-box">
                  <strong>Affected session:</strong> <code>${f.agentName}</code> (${f.harnessLabel},
                  simulated session). Restarting interrupts any in-flight tool turn. No real agent
                  process is restarted in this prototype.
                </div>
                <sl-checkbox
                  ?checked=${s.restartConfirmed}
                  data-testid="mcp-restart-confirm-checkbox"
                  @sl-change=${(e: Event): void => {
                    const target = e.target as HTMLInputElement;
                    mcpAuthPrototype.setRestartConfirmed(Boolean(target.checked));
                  }}
                >
                  I confirm simulating a restart of ${f.agentName} to apply this connection.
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
              ${s.activationMode === 'restart'
                ? 'Restart agent (simulated)'
                : 'Reconnect MCP (simulated)'}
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
            The pending request stays visible. Connecting an account does not automatically rerun an
            agent action.
          </p>
        `;

      case 'activating':
        return html`
          <div class="progress-row" data-testid="mcp-review-activating">
            <sl-spinner></sl-spinner>
            <div>
              <h3>
                ${s.activationMode === 'restart'
                  ? `Simulating restart of ${f.agentName}…`
                  : `Simulating MCP reconnect for ${f.agentName}…`}
              </h3>
              <p class="muted">Applying the simulated connection; access check runs next.</p>
            </div>
          </div>
        `;

      case 'checking_access':
        return html`
          <div class="progress-row" data-testid="mcp-review-checking-access">
            <sl-spinner></sl-spinner>
            <div>
              <h3>Running simulated authenticated access check…</h3>
              <p class="muted">
                Verifying a harmless read-only MCP operation against <code>${f.serverHost}</code>.
              </p>
            </div>
          </div>
        `;

      case 'activation_failed':
        return html`
          <div class="callout callout-danger" data-testid="mcp-review-activation-failed">
            <strong>Activation failed (simulated).</strong> Your fictional account remains
            connected, but ${f.agentName} could not apply the connection. Toggle off
            <em>Fail activation</em> in Scenario controls to succeed on retry.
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
            <strong>Simulated access check failed.</strong> Consent succeeded and the agent
            reconnected, but the read-only access check to <code>${f.serverHost}</code> returned an
            error. The agent is <strong>not</strong> marked Ready. Toggle off
            <em>Fail access check</em> in Scenario controls and retry.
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
            <sl-badge variant="success" pill>Ready · Simulated access verified</sl-badge>
          </div>
          <h3>${f.serverName} is ready for ${f.agentName}</h3>
          <p>
            The simulated authenticated access check succeeded. Continuing the original task is
            explicit — nothing was automatically rerun.
          </p>
          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-review-return-to-chat-btn"
              @click=${(): void => navigateTo(returnHref)}
            >
              ${s.entrySource === 'template'
                ? 'Return to template setup'
                : 'Return to chat to continue request'}
            </sl-button>
            <sl-button
              variant="default"
              data-testid="mcp-review-duplicate-return-btn"
              @click=${(): void => {
                mcpAuthPrototype.simulateLateOrDuplicateReturn(
                  s.lastCompletedAttemptId ?? undefined
                );
              }}
            >
              Simulate duplicate return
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
        return 'Sign-in attempt expired';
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
