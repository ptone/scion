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
 * Unobtrusive sidebar toggle + slide-out drawer for MCP auth UX prototype
 * scenario controls. Keeps the main UX canvas streamlined by default while
 * preserving a persistent Prototype notice and one-click access to all
 * scenario controls, viewer/activation modes, fault toggles, and reset.
 */

import { LitElement, html, css, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import {
  mcpAuthPrototype,
  type ActivationMode,
  type McpAuthSnapshot,
  type ViewerMode,
} from './controller.js';

@customElement('scion-mcp-auth-prototype-banner')
export class ScionMcpAuthPrototypeBanner extends LitElement {
  @state()
  private snapshot: McpAuthSnapshot = mcpAuthPrototype.getSnapshot();

  @state()
  private drawerOpen = false;

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: contents;
    }

    .sidebar-dock {
      position: fixed;
      left: 0.75rem;
      bottom: 0.75rem;
      z-index: 40;
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.375rem 0.625rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius, 0.5rem);
      box-shadow: 0 2px 8px color-mix(in srgb, var(--scion-text) 10%, transparent);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .drawer-body {
      display: flex;
      flex-direction: column;
      gap: 1rem;
      color: var(--scion-text);
      font-size: 0.85rem;
    }

    .notice-box {
      background: var(--scion-warning-bg, var(--scion-bg-subtle));
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm, 0.25rem);
      padding: 0.625rem 0.75rem;
      font-size: 0.8rem;
      line-height: 1.45;
    }

    .section {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.45rem;
    }

    .section-label {
      font-weight: 600;
      color: var(--scion-text-muted);
      font-size: 0.72rem;
      text-transform: uppercase;
      letter-spacing: 0.05em;
    }

    .btn-row {
      display: flex;
      flex-wrap: wrap;
      gap: 0.4rem;
    }

    .state-pill {
      font-family: var(--scion-font-mono);
      font-size: 0.78rem;
      padding: 0.25rem 0.5rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      width: fit-content;
    }

    .disclaimer {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      line-height: 1.4;
    }

    .log-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.35rem;
      font-family: var(--scion-font-mono);
      font-size: 0.74rem;
    }

    .log-item {
      padding: 0.3rem 0.45rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      background: var(--scion-bg-subtle);
      word-break: break-word;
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
      <div class="sidebar-dock" role="region" aria-label="Prototype controls toggle">
        <sl-badge variant="warning" pill>Prototype</sl-badge>
        <sl-button
          size="small"
          variant="default"
          data-testid="proto-sidebar-toggle"
          @click=${(): void => {
            this.drawerOpen = !this.drawerOpen;
          }}
        >
          <sl-icon slot="prefix" name="sliders"></sl-icon>
          ${this.drawerOpen ? 'Hide controls' : 'Controls'}
        </sl-button>
      </div>

      <sl-drawer
        label="Prototype Controls"
        placement="start"
        ?open=${this.drawerOpen}
        data-testid="proto-controls-drawer"
        @sl-hide=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          this.drawerOpen = false;
        }}
      >
        <div class="drawer-body" data-testid="proto-controls-panel">
          <div class="notice-box">
            <strong>Simulated authorization prototype.</strong> No real OAuth, credentials, provider
            callbacks, or agent starts/restarts.
          </div>

          <div class="section">
            <span class="section-label">Current state</span>
            <span class="state-pill" data-testid="proto-state-pill">
              state: ${s.state}${s.activeAttemptId ? ` · ${s.activeAttemptId}` : ''}
            </span>
          </div>

          <div class="section">
            <span class="section-label">Prototype views</span>
            <div class="btn-row">
              <sl-button
                size="small"
                variant="default"
                data-testid="proto-nav-chat"
                @click=${(): void => {
                  this.drawerOpen = false;
                  navigateTo(s.chatReturnPath);
                }}
              >
                <sl-icon slot="prefix" name="chat-dots"></sl-icon>
                Chat
              </sl-button>
              <sl-button
                size="small"
                variant="default"
                data-testid="proto-nav-review"
                @click=${(): void => {
                  this.drawerOpen = false;
                  navigateTo('/prototype/mcp-auth/review');
                }}
              >
                Review
              </sl-button>
              <sl-button
                size="small"
                variant="default"
                data-testid="proto-nav-template"
                @click=${(): void => {
                  this.drawerOpen = false;
                  navigateTo('/prototype/mcp-auth/template');
                }}
              >
                <sl-icon slot="prefix" name="file-earmark"></sl-icon>
                Template setup
              </sl-button>
            </div>
          </div>

          <div class="section">
            <span class="section-label">Viewer (illustrative)</span>
            <div class="btn-row">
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
            <span class="disclaimer">
              Illustrative presentation scenario, not a tested authorization mechanism.
            </span>
          </div>

          <div class="section">
            <span class="section-label">Activation variant</span>
            <div class="btn-row">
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
          </div>

          <div class="section">
            <span class="section-label">Simulated faults</span>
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

          <div class="section">
            <span class="section-label">Edge-case triggers</span>
            <div class="btn-row">
              <sl-button
                size="small"
                variant="default"
                data-testid="proto-simulate-stale-return"
                @click=${(): void => {
                  mcpAuthPrototype.simulateLateOrDuplicateReturn();
                }}
              >
                Late/duplicate return
              </sl-button>
              <sl-button
                size="small"
                variant="default"
                data-testid="proto-reset-btn"
                @click=${(): void => mcpAuthPrototype.resetScenario()}
              >
                <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
                Reset scenario
              </sl-button>
            </div>
          </div>

          <sl-details summary="Attempt & transition log (${s.eventLog.length})">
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
        </div>
      </sl-drawer>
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
