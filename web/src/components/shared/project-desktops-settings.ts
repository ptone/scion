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
 * Project Settings → Desktops: the project's Desktops opt-in and the way to
 * desktop cleanup. The toggle is offered only with `canConfigure`; the Hub
 * decides every request itself.
 *
 * Every reply is tied to the context it was sent in (project, actor,
 * authority, mounted element) by a counter that only moves forward, so a late
 * reply is dropped even when the values have since changed back.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { live } from 'lit/directives/live.js';

import { apiFetch } from '../../client/api.js';
import { buildDesktopCleanupPath, buildProjectDesktopsPath } from '../../client/desktop-routes.js';
import { readDesktopErrorCode } from '../desktop/api-error.js';

type ReadResult = { enabled: boolean } | { failure: 'access' | 'unavailable' };

interface Notice {
  variant: 'success' | 'warning' | 'danger';
  text: string;
}

const ACCESS_LOST = 'You can no longer change the Desktops setting for this project.';
const UNCONFIRMED = 'The save could not be confirmed. Reload the page to see the current setting.';

function describe(enabled: boolean): string {
  return enabled ? 'enabled' : 'disabled';
}

/** Copy for a save the Hub refused without changing anything, keyed on its code. */
const REFUSALS: Record<string, string> = {
  desktop_settings_stale:
    'This setting changed somewhere else, so nothing was saved. Review the current value and save again.',
  forbidden: 'You do not have permission to change this setting.',
  not_found: ACCESS_LOST,
  experiment_disabled: 'Desktops are not available on this Hub.',
  unauthorized: 'Sign in again, then save.',
};

@customElement('scion-project-desktops-settings')
export class ScionProjectDesktopsSettings extends LitElement {
  @property({ type: String }) projectId = '';
  @property({ type: String }) actorId = '';
  @property({ type: Boolean }) canConfigure = false;

  /** The stored value as last read, or null while it is not known. */
  @state() private stored: boolean | null = null;
  @state() private draft = false;
  @state() private saving = false;
  @state() private notice: Notice | null = null;

  private epoch = 0;

  static override styles = css`
    :host {
      display: block;
    }

    .controls {
      display: flex;
      flex-direction: column;
      align-items: flex-start;
      gap: 0.75rem;
    }

    p {
      margin: 0.5rem 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .warning {
      color: var(--scion-warning-800);
    }

    .links {
      display: flex;
      flex-wrap: wrap;
      gap: 1rem;
      margin-top: 0.75rem;
      font-size: 0.875rem;
    }

    .links a {
      color: var(--scion-primary);
    }
  `;

  override willUpdate(changed: PropertyValues): void {
    if (changed.has('projectId') || changed.has('actorId') || changed.has('canConfigure')) {
      this.restart();
    }
  }

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.hasUpdated) this.restart();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.epoch += 1;
  }

  /** Drops everything belonging to the previous context and reads again. */
  private restart(): void {
    const epoch = ++this.epoch;
    this.stored = null;
    this.draft = false;
    this.saving = false;
    this.notice = null;
    if (!this.canConfigure || !this.projectId) return;
    void this.read().then((result) => {
      if (epoch !== this.epoch) return;
      if ('enabled' in result) {
        this.stored = this.draft = result.enabled;
        return;
      }
      this.notice = {
        variant: 'danger',
        text:
          result.failure === 'access'
            ? ACCESS_LOST
            : 'The Desktops setting could not be loaded. Reload the page to try again.',
      };
    });
  }

  private url(): string {
    return `/api/v1/projects/${encodeURIComponent(this.projectId)}/desktop-settings`;
  }

  private async read(): Promise<ReadResult> {
    try {
      const res = await apiFetch(this.url(), { authErrors: 'caller' });
      if (res.ok) {
        const body = (await res.json()) as { enabled?: unknown };
        if (typeof body.enabled === 'boolean') return { enabled: body.enabled };
        return { failure: 'unavailable' };
      }
      return { failure: res.status === 403 || res.status === 404 ? 'access' : 'unavailable' };
    } catch {
      return { failure: 'unavailable' };
    }
  }

  private async save(): Promise<void> {
    if (this.saving || this.stored === null) return;
    const expectedEnabled = this.stored;
    const enabled = this.draft;
    const epoch = ++this.epoch;
    this.saving = true;
    this.notice = null;

    let saved = false;
    let refusal = '';
    try {
      const res = await apiFetch(this.url(), {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled, expectedEnabled }),
        authErrors: 'caller',
      });
      saved = res.ok;
      if (!res.ok) {
        const code = await readDesktopErrorCode(res);
        refusal = Object.hasOwn(REFUSALS, code) ? REFUSALS[code] : '';
      }
    } catch {
      // The reply was lost: the read below reports what is stored now.
    }
    if (epoch !== this.epoch) return;

    // Nothing is claimed, and nothing is resent, without reading back.
    const readback = await this.read();
    if (epoch !== this.epoch) return;
    this.saving = false;
    if (!('enabled' in readback)) {
      this.stored = null;
      this.notice = {
        variant: 'danger',
        text: readback.failure === 'access' ? ACCESS_LOST : UNCONFIRMED,
      };
      return;
    }
    this.stored = this.draft = readback.enabled;
    const current = `Desktops are currently ${describe(readback.enabled)} for this project.`;
    if (saved && readback.enabled === enabled) {
      this.notice = {
        variant: 'success',
        text: `Desktops ${describe(enabled)} for this project.`,
      };
    } else if (refusal) {
      this.notice = { variant: 'warning', text: `${refusal} ${current}` };
    } else {
      this.notice = {
        variant: 'warning',
        text: `The result of your save is not certain. ${current}`,
      };
    }
  }

  private renderControls(): TemplateResult {
    return html`
      <div class="controls">
        <sl-switch
          data-testid="desktops-enabled-switch"
          .checked=${live(this.draft)}
          ?disabled=${this.saving || this.stored === null}
          @sl-change=${(e: Event): void => {
            this.draft = (e.target as HTMLInputElement).checked;
          }}
          >Enable Desktops for this project</sl-switch
        >
        <sl-button
          variant="primary"
          size="small"
          data-testid="desktops-settings-save"
          ?loading=${this.saving}
          ?disabled=${this.saving || this.stored === null || this.draft === this.stored}
          @click=${(): void => {
            void this.save();
          }}
          >Save</sl-button
        >
      </div>
      <p data-testid="desktops-broker-readiness">
        Runtime Broker readiness: unknown. Saving this setting does not check or start a broker.
      </p>
    `;
  }

  override render(): TemplateResult {
    return html`
      ${this.canConfigure ? this.renderControls() : nothing}
      ${this.notice
        ? html`<sl-alert
            variant=${this.notice.variant}
            open
            role=${this.notice.variant === 'success' ? 'status' : 'alert'}
            data-testid="desktops-settings-notice"
            >${this.notice.text}</sl-alert
          >`
        : nothing}
      <p class="warning" data-testid="desktops-disable-warning">
        Disabling Desktops does not delete existing desktops. They can keep incurring charges until
        each one is deleted and its cleanup is confirmed.
      </p>
      <div class="links">
        ${this.stored === true
          ? html`<a href=${buildProjectDesktopsPath(this.projectId)}>Open Desktops</a>`
          : nothing}
        <a href=${buildDesktopCleanupPath(this.projectId)} data-testid="desktops-cleanup-link"
          >Desktop cleanup</a
        >
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-desktops-settings': ScionProjectDesktopsSettings;
  }
}
