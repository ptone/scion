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
 * Second entry point: Template authoring MCP requirement & separate explicitly
 * labeled hypothetical saved-account reuse scenario (/prototype/mcp-auth/template).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { navigateTo } from '../../client/main.js';
import {
  MCP_AUTH_FIXTURE,
  mcpAuthPrototype,
  type McpAuthSnapshot,
  type TemplateServerRequirement,
} from './controller.js';
import './shared-banner.js';

const OPTIONAL_CLOUD_SERVER: TemplateServerRequirement = {
  id: 'acme-cloud-mcp',
  name: 'Acme Cloud Run MCP (Simulated)',
  endpoint: 'https://cloudrun-mcp.acme-example.invalid/mcp',
  authHost: 'auth.acme-example.invalid',
  transport: 'streamable-http',
  scopes: ['cloudrun.services:read'],
  requiredPerUser: true,
};

@customElement('scion-page-mcp-auth-template')
export class ScionPageMcpAuthTemplate extends LitElement {
  @state()
  private snapshot: McpAuthSnapshot = mcpAuthPrototype.getSnapshot();

  @state()
  private samNoticeShown = false;

  private unsubscribe: (() => void) | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .page {
      max-width: 54rem;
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
      font-size: 0.875rem;
      line-height: 1.55;
      color: var(--scion-text);
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: 0.825rem;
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

    .card-hypothetical {
      border-style: dashed;
      background: var(--scion-bg-subtle);
    }

    .row-between {
      display: flex;
      justify-content: space-between;
      align-items: center;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .server-item {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius, 0.5rem);
      padding: 0.875rem 1rem;
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .meta-grid {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem 1.25rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      align-items: center;
    }

    .callout {
      border-left: 3px solid var(--scion-warning-text);
      background: var(--scion-surface);
      padding: 0.75rem 1rem;
      border-radius: var(--scion-radius-sm, 0.25rem);
      font-size: 0.85rem;
    }

    .kv-row {
      display: flex;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.5rem 0;
      border-top: 1px solid var(--scion-border);
      border-bottom: 1px solid var(--scion-border);
      font-size: 0.875rem;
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
    const hasOptional = s.templateServers.some((srv) => srv.id === OPTIONAL_CLOUD_SERVER.id);

    return html`
      <div class="page" data-testid="mcp-auth-template-page">
        <scion-mcp-auth-prototype-banner></scion-mcp-auth-prototype-banner>

        <div>
          <div class="eyebrow">Template authoring entry (simulated) · Release assistant</div>
          <h2>Release assistant — MCP server requirements</h2>
        </div>

        <section class="card" data-testid="mcp-template-servers-card">
          <div class="row-between">
            <h3>Required MCP servers</h3>
            <sl-badge variant="neutral" pill>No credentials stored in template</sl-badge>
          </div>
          <p class="muted">
            The template stores only server endpoints and auth requirements. Each user connects
            their own account when creating or testing an agent.
          </p>

          ${s.templateServers.map(
            (srv) => html`
              <div class="server-item" data-testid="mcp-template-server-${srv.id}">
                <div class="row-between">
                  <strong>${srv.name}</strong>
                  <div class="actions">
                    <sl-badge variant="warning" pill>Requires each user’s account</sl-badge>
                    ${srv.id !== 'acme-github-mcp'
                      ? html`
                          <sl-button
                            size="small"
                            variant="text"
                            data-testid="mcp-template-remove-optional-btn"
                            @click=${(): void => mcpAuthPrototype.removeTemplateServer(srv.id)}
                          >
                            Remove
                          </sl-button>
                        `
                      : nothing}
                  </div>
                </div>
                <div class="meta-grid">
                  <span>Endpoint: <code>${srv.endpoint}</code></span>
                  <span>Transport: <code>${srv.transport}</code></span>
                  <span>Scopes: <code>${srv.scopes.join(', ')}</code></span>
                </div>
              </div>
            `
          )}

          <div class="actions">
            ${!hasOptional
              ? html`
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="mcp-template-add-server-btn"
                    @click=${(): void => mcpAuthPrototype.addTemplateServer(OPTIONAL_CLOUD_SERVER)}
                  >
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Add fictional Cloud Run MCP requirement
                  </sl-button>
                `
              : nothing}
          </div>

          <div class="kv-row">
            <span class="muted">First-slice test connection (${f.agentName})</span>
            <strong data-testid="mcp-template-connection-status">
              ${s.state === 'ready'
                ? 'Ready (simulated access verified)'
                : s.state === 'connected_activation_needed'
                  ? 'Account connected · Activation needed'
                  : `Not ready (${s.state})`}
            </strong>
          </div>

          <div class="actions">
            <sl-button
              variant="primary"
              data-testid="mcp-template-connect-btn"
              @click=${(): void => {
                mcpAuthPrototype.openReview('template');
                navigateTo('/prototype/mcp-auth/review');
              }}
            >
              ${s.state === 'ready' ? 'Manage connection for this agent' : 'Connect for this agent'}
            </sl-button>
            <sl-button variant="default" @click=${(): void => navigateTo(s.chatReturnPath)}>
              Return to #release-planning chat
            </sl-button>
          </div>
        </section>

        <section class="card card-hypothetical" data-testid="mcp-template-hypothetical-reuse">
          <div class="row-between">
            <h3>Hypothetical: Saved-Account Reuse (Not Proven)</h3>
            <sl-badge variant="warning" pill>Hypothetical UX · Not proven</sl-badge>
          </div>

          <div class="callout">
            <strong>Separate hypothetical scenario:</strong> Reusing a saved personal connection
            across new agents requires a validated credential persistence and refresh-rotation
            contract. It is <strong>not</strong> proven in the first slice and is shown here only to
            illustrate the intended per-user isolation boundary.
          </div>

          <div class="actions">
            <span class="muted">Preview template usage as:</span>
            <sl-button
              size="small"
              variant=${s.templateViewer === 'pat' ? 'primary' : 'default'}
              data-testid="mcp-template-viewer-pat"
              @click=${(): void => {
                this.samNoticeShown = false;
                mcpAuthPrototype.setTemplateViewer('pat');
              }}
            >
              Pat (template author)
            </sl-button>
            <sl-button
              size="small"
              variant=${s.templateViewer === 'sam' ? 'primary' : 'default'}
              data-testid="mcp-template-viewer-sam"
              @click=${(): void => {
                mcpAuthPrototype.setTemplateViewer('sam');
              }}
            >
              Sam (teammate)
            </sl-button>
          </div>

          ${s.templateViewer === 'pat'
            ? html`
                <div class="kv-row" data-testid="mcp-template-reuse-pat">
                  <span>Pat’s private personal connection (hypothetical)</span>
                  <strong>
                    ${s.hypotheticalSavedConnection
                      ? `${f.ownerIdentity} · Hypothetically saved (private to Pat)`
                      : 'None yet — complete Connect for this agent above to preview'}
                  </strong>
                </div>
                <p class="muted">
                  Sharing the Release assistant template never shares Pat’s authorization or
                  credentials.
                </p>
              `
            : html`
                <div class="kv-row" data-testid="mcp-template-reuse-sam">
                  <span>Sam’s connection for Acme GitHub MCP (Simulated)</span>
                  <strong
                    >Not connected — must use Sam’s own identity (${f.teammateIdentity})</strong
                  >
                </div>
                <p class="muted">
                  Pat’s authorization is strictly private and never inherited by teammates using the
                  same template.
                </p>
                <div class="actions">
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="mcp-template-sam-connect-btn"
                    @click=${(): void => {
                      this.samNoticeShown = true;
                    }}
                  >
                    Connect Sam’s fictional account (illustrative)
                  </sl-button>
                </div>
                ${this.samNoticeShown
                  ? html`
                      <p class="muted" data-testid="mcp-template-sam-notice">
                        Illustrative only: Sam would enter a separate private consent flow as
                        <code>${f.teammateIdentity}</code> without seeing or reusing Pat’s account.
                      </p>
                    `
                  : nothing}
              `}
        </section>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-mcp-auth-template': ScionPageMcpAuthTemplate;
  }
}
