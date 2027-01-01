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
 * Desktop cleanup (`/projects/:projectId/desktop-cleanup`): the desktops left
 * over in a project whose Desktops opt-in is off, limited by the Hub to those
 * the caller may delete. Gated on `hub.desktops`.
 *
 * Replies are tied to a context counter that only moves forward. It moves on a
 * change of project or actor, on leaving the page, on a flag change, and when
 * a reply shows that the opt-in or the caller's access changed. A reply from an
 * earlier context changes nothing, even if the values have since changed back.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { PageData } from '../../shared/types.js';
import { apiFetch } from '../../client/api.js';
import { current, projectTrail } from '../../client/crumbs.js';
import { buildProjectDesktopsPath, parseDesktopCleanupRoute } from '../../client/desktop-routes.js';
import { dispatchPageTitle } from '../../client/page-title.js';
import { projectLabelNow } from '../../client/project-label.js';
import {
  DESKTOPS_FLAG,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
} from '../../utils/feature-flags.js';
import { showToast } from '../../utils/toast.js';
import { readDesktopErrorCode } from '../desktop/api-error.js';
import {
  classifyDeleteResponse,
  deleteOutcomeMessage,
  isConfirmedDelete,
  lostReplyOutcome,
  offersDeleteRetry,
  type DeleteOutcome,
  type DeleteOutcomeKind,
} from '../desktop/delete-outcome.js';
import '../shared/breadcrumb.js';
import './not-found.js';

interface CleanupItem {
  id: string;
  name: string;
  cleanup_state: 'active' | 'pending';
}

type ListProblem = 'enabled' | 'denied' | 'unauthorized' | 'busy' | 'failed';

const PROBLEM_COPY: Record<ListProblem, string> = {
  enabled: 'Desktops are enabled for this project. Manage them from the Desktops page.',
  denied: 'Desktop cleanup is not available to you for this project.',
  unauthorized: 'Sign in again to continue.',
  busy: 'The Hub is busy. Wait a moment, then refresh.',
  failed: 'The cleanup list could not be loaded. Refresh to try again.',
};

@customElement('scion-page-project-desktop-cleanup')
export class ScionPageProjectDesktopCleanup extends LitElement {
  @property({ type: Object }) pageData: PageData | null = null;
  @property({ type: String }) projectId = '';

  @state() private enabled = false;
  @state() private items: CleanupItem[] | null = null;
  @state() private loading = false;
  @state() private problem: ListProblem | null = null;
  /** The one Delete in flight; its identity says whose reply may clear it. */
  @state() private deleting: { id: string } | null = null;
  /** Unresolved Delete outcome per desktop that still offers a retry. */
  @state() private notices: Record<string, DeleteOutcomeKind> = {};

  private context = 0;
  private listSequence = 0;
  private actorId = '';

  private readonly boundOnFlagsChanged = (): void => {
    const next = isFeatureEnabled(DESKTOPS_FLAG);
    if (next === this.enabled) return;
    this.enabled = next;
    this.resetContext();
    void this.load();
  };

  static override styles = css`
    :host {
      display: block;
    }

    h1 {
      margin: 0;
      font-size: 1.5rem;
      color: var(--scion-text);
    }

    p {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    ul {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding: 0;
      list-style: none;
    }

    li {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 1rem 1.25rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .name {
      font-weight: 600;
      color: var(--scion-text);
    }

    .row-notice {
      font-size: 0.8125rem;
      color: var(--scion-warning-800);
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 1rem;
    }

    a {
      color: var(--scion-primary);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = isFeatureEnabled(DESKTOPS_FLAG);
    this.projectId ||=
      parseDesktopCleanupRoute(this.pageData?.path || window.location.pathname) ?? '';
    if (this.hasUpdated) {
      this.resetContext();
      void this.load();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.context += 1;
  }

  override willUpdate(changed: PropertyValues): void {
    const actorId = this.pageData?.user?.id ?? '';
    const actorChanged = actorId !== this.actorId;
    this.actorId = actorId;
    if (!this.hasUpdated || actorChanged || changed.has('projectId')) {
      this.resetContext();
      void this.load();
    }
  }

  /** Forgets names, outcomes and busy state, and disowns every pending reply. */
  private resetContext(): void {
    this.context += 1;
    this.items = null;
    this.problem = null;
    this.loading = false;
    this.deleting = null;
    this.notices = {};
  }

  private async load(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    const context = this.context;
    const sequence = ++this.listSequence;
    const stale = (): boolean => context !== this.context || sequence !== this.listSequence;
    dispatchPageTitle(
      this,
      'Desktop cleanup',
      projectLabelNow(this.projectId)?.label || this.projectId
    );
    this.loading = true;
    let problem: ListProblem | null = null;
    let items: CleanupItem[] = [];
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/desktop-cleanup`,
        { authErrors: 'caller' }
      );
      if (res.ok) {
        const body = (await res.json()) as { items?: CleanupItem[] };
        if (!Array.isArray(body.items)) problem = 'failed';
        else items = body.items;
      } else {
        const code = await readDesktopErrorCode(res);
        if (code === 'desktops_enabled') problem = 'enabled';
        else if (res.status === 401) problem = 'unauthorized';
        else if (res.status === 403 || res.status === 404) problem = 'denied';
        else problem = res.status === 429 ? 'busy' : 'failed';
      }
    } catch {
      problem = 'failed';
    }
    if (stale()) return;
    if (problem === 'enabled' || problem === 'denied' || problem === 'unauthorized') {
      // The opt-in or the caller's access changed under this page.
      this.resetContext();
      this.problem = problem;
      return;
    }
    this.loading = false;
    this.problem = problem;
    // A transient failure keeps what this context already showed.
    if (problem) return;
    this.items = items;
    // A list that no longer offers the row may mean it is gone or that the
    // caller lost the right to it; either way its Delete reply is disowned.
    if (this.deleting && !items.some((item) => item.id === this.deleting?.id)) {
      this.deleting = null;
    }
    this.notices = Object.fromEntries(
      Object.entries(this.notices).filter(([id]) => items.some((item) => item.id === id))
    );
  }

  private async deleteDesktop(item: CleanupItem): Promise<void> {
    if (this.deleting) return;
    const context = this.context;
    const pending = { id: item.id };
    this.deleting = pending;
    let outcome: DeleteOutcome;
    try {
      const res = await apiFetch(`/api/v1/desktops/${encodeURIComponent(item.id)}`, {
        method: 'DELETE',
        authErrors: 'caller',
      });
      outcome = await classifyDeleteResponse(res, item.id);
    } catch {
      outcome = lostReplyOutcome();
    }
    if (context !== this.context || this.deleting !== pending) return;
    this.deleting = null;

    const message = deleteOutcomeMessage(outcome.kind, item.name);
    const { [item.id]: _previous, ...others } = this.notices;
    if (isConfirmedDelete(outcome.kind)) {
      this.notices = others;
      this.items = this.items?.filter((other) => other.id !== item.id) ?? null;
      showToast(message, 'neutral');
      // A list requested before this reply may still name the row: replace it.
      if (this.loading) void this.load();
    } else if (offersDeleteRetry(outcome.kind)) {
      this.notices = { ...others, [item.id]: outcome.kind };
      showToast(message, outcome.kind === 'pending_cleanup' ? 'warning' : 'danger');
    } else {
      // Access to this desktop is gone: forget what was shown and look again.
      this.resetContext();
      showToast(message, 'warning');
      void this.load();
    }
  }

  private renderItem(item: CleanupItem): TemplateResult {
    const notice = this.notices[item.id];
    return html`
      <li data-testid="desktop-cleanup-row" data-desktop-id=${item.id}>
        <div>
          <div class="name">${item.name}</div>
          <div>
            <sl-badge variant=${item.cleanup_state === 'pending' ? 'warning' : 'neutral'}
              >${item.cleanup_state === 'pending' ? 'Cleanup pending' : 'Not deleted'}</sl-badge
            >
          </div>
          ${notice
            ? html`<div class="row-notice" role="status">
                ${deleteOutcomeMessage(notice, item.name)}
              </div>`
            : nothing}
        </div>
        <sl-button
          variant="danger"
          outline
          size="small"
          data-testid="desktop-cleanup-delete"
          ?loading=${this.deleting?.id === item.id}
          ?disabled=${this.deleting !== null}
          @click=${(): void => {
            void this.deleteDesktop(item);
          }}
        >
          <sl-icon slot="prefix" name="trash"></sl-icon>
          ${notice || item.cleanup_state === 'pending' ? 'Retry Delete' : 'Delete'}
        </sl-button>
      </li>
    `;
  }

  override render(): TemplateResult {
    if (!this.enabled) {
      return html`<scion-page-404 data-gated-by=${DESKTOPS_FLAG}></scion-page-404>`;
    }
    const label = projectLabelNow(this.projectId)?.label || this.projectId;
    const crumbs = [...projectTrail({ id: this.projectId, label }), current('Desktop cleanup')];
    return html`
      <scion-breadcrumb .items=${crumbs}></scion-breadcrumb>
      <h1>Desktop cleanup</h1>
      <p>
        Desktops remaining while this project's Desktops setting is off. A desktop can keep
        incurring charges until it is deleted and its cleanup is confirmed.
      </p>
      <div class="actions">
        <sl-button
          size="small"
          data-testid="desktop-cleanup-refresh"
          ?loading=${this.loading}
          @click=${(): void => {
            void this.load();
          }}
        >
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
        </sl-button>
        ${this.problem === 'enabled'
          ? html`<a href=${buildProjectDesktopsPath(this.projectId)}>Open Desktops</a>`
          : nothing}
      </div>
      ${this.problem
        ? html`<p role="alert" data-testid="desktop-cleanup-problem">
            ${PROBLEM_COPY[this.problem]}
          </p>`
        : nothing}
      ${this.items === null
        ? this.loading
          ? html`<sl-spinner></sl-spinner>`
          : nothing
        : this.items.length === 0
          ? html`<p data-testid="desktop-cleanup-empty">
              No desktops are listed for you to clean up. This does not confirm that all broker
              capacity or charges have been released.
            </p>`
          : html`<ul>
              ${this.items.map((item) => this.renderItem(item))}
            </ul>`}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-project-desktop-cleanup': ScionPageProjectDesktopCleanup;
  }
}
