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
 * Persistent prototype notice banner and scenario control strip shared across
 * the MCP authorization UX prototype surfaces (chat, private review, simulated
 * provider, and template setup).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import {
  mcpAuthPrototype,
  type ActivationMode,
  type McpAuthSnapshot,
  type ViewerMode,
} from './controller.js';

@customElement('scion-mcp-auth-prototype-banner')
export class ScionMcpAuthPrototypeBanner extends LitElement {
  @property({ type: Boolean })
  compact = false;

  @state()
  private snapshot: McpAuthSnapshot = mcpAuthPrototype.getSnapshot();

  @state()
  private controlsOpen = false;

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .banner {
      background: var(--scion-warning-bg, var(--scion-bg-subtle));
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.625rem 0.875rem;
      color: var(--scion-text);
      font-size: 0.8125rem;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .top-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem 0.75rem;
    }

    .notice {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      min-width: 0;
    }

    .notice-text {
      line-height: 1.35;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .controls {
      border-top: 1px solid var(--scion-border);
      padding-top: 0.625rem;
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem 1.25rem;
      align-items: center;
    }

    .control-group {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .control-label {
      font-weight: 600;
      color: var(--scion-text-muted);
      font-size: 0.75rem;
      text-transform: uppercase;
      letter-spacing: 0.04em;
    }

    .state-pill {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      padding: 0.125rem 0.45rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
    }

    .disclaimer {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      width: 100%;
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
      <div class="banner" role="region" aria-label="Prototype simulated authorization notice">
        <div class="top-row">
          <div class="notice">
            <sl-badge variant="warning" pill>Prototype · Simulated</sl-badge>
            <span class="notice-text">
              <strong>Simulated MCP authorization UX</strong> — no real OAuth, credentials, provider
              callbacks, or agent starts/restarts.
            </span>
          </div>
          <div class="actions">
            <span class="state-pill" data-testid="proto-state-pill">
              state: ${s.state}${s.activeAttemptId ? ` · ${s.activeAttemptId}` : ''}
            </span>
            <sl-button
              size="small"
              variant="default"
              @click=${(): void => {
                this.controlsOpen = !this.controlsOpen;
              }}
            >
              <sl-icon slot="prefix" name="sliders"></sl-icon>
              ${this.controlsOpen ? 'Hide controls' : 'Scenario controls'}
            </sl-button>
            <sl-button
              size="small"
              variant="default"
              @click=${(): void => navigateTo(s.chatReturnPath)}
            >
              <sl-icon slot="prefix" name="chat-dots"></sl-icon>
              Chat
            </sl-button>
            <sl-button
              size="small"
              variant="default"
              @click=${(): void => navigateTo('/prototype/mcp-auth/template')}
            >
              <sl-icon slot="prefix" name="file-earmark"></sl-icon>
              Template setup
            </sl-button>
            <sl-button
              size="small"
              variant="default"
              data-testid="proto-reset-btn"
              @click=${(): void => mcpAuthPrototype.resetScenario()}
            >
              <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
              Reset
            </sl-button>
          </div>
        </div>

        ${this.controlsOpen
          ? html`
              <div class="controls" data-testid="proto-controls-panel">
                <div class="control-group">
                  <span class="control-label">Viewer (illustrative):</span>
                  <sl-button
                    size="small"
                    variant=${s.viewerMode === 'owner' ? 'primary' : 'default'}
                    data-testid="proto-viewer-owner"
                    @click=${(): void => this.setViewer('owner')}
                  >
                    Pat (intended owner)
                  </sl-button>
                  <sl-button
                    size="small"
                    variant=${s.viewerMode === 'other_participant' ? 'primary' : 'default'}
                    data-testid="proto-viewer-other"
                    @click=${(): void => this.setViewer('other_participant')}
                  >
                    Sam (other participant)
                  </sl-button>
                </div>

                <div class="control-group">
                  <span class="control-label">Activation variant:</span>
                  <sl-button
                    size="small"
                    variant=${s.activationMode === 'reconnect' ? 'primary' : 'default'}
                    data-testid="proto-activation-reconnect"
                    @click=${(): void => this.setActivation('reconnect')}
                  >
                    Reconnect MCP
                  </sl-button>
                  <sl-button
                    size="small"
                    variant=${s.activationMode === 'restart' ? 'primary' : 'default'}
                    data-testid="proto-activation-restart"
                    @click=${(): void => this.setActivation('restart')}
                  >
                    Restart agent
                  </sl-button>
                </div>

                <div class="control-group">
                  <span class="control-label">Simulated faults:</span>
                  <sl-checkbox
                    size="small"
                    ?checked=${s.faults.failActivation}
                    data-testid="proto-fault-activation"
                    @sl-change=${(e: Event): void => {
                      const target = e.target as HTMLInputElement;
                      mcpAuthPrototype.setFault('failActivation', Boolean(target.checked));
                    }}
                  >
                    Fail activation
                  </sl-checkbox>
                  <sl-checkbox
                    size="small"
                    ?checked=${s.faults.failAccessCheck}
                    data-testid="proto-fault-access"
                    @sl-change=${(e: Event): void => {
                      const target = e.target as HTMLInputElement;
                      mcpAuthPrototype.setFault('failAccessCheck', Boolean(target.checked));
                    }}
                  >
                    Fail access check
                  </sl-checkbox>
                </div>

                <div class="control-group">
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="proto-simulate-stale-return"
                    @click=${(): void => {
                      mcpAuthPrototype.simulateLateOrDuplicateReturn();
                    }}
                  >
                    Simulate late/duplicate return
                  </sl-button>
                </div>

                <div class="disclaimer">
                  Viewer mode is an illustrative presentation scenario, not a tested authorization
                  mechanism.
                </div>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private setViewer(mode: ViewerMode): void {
    mcpAuthPrototype.setViewerMode(mode);
  }

  private setActivation(mode: ActivationMode): void {
    mcpAuthPrototype.setActivationMode(mode);
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-mcp-auth-prototype-banner': ScionMcpAuthPrototypeBanner;
  }
}
