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
 * In-memory prototype scenario controller for the MCP client auth UX prototype.
 *
 * PROTOTYPE ONLY:
 * - No real OAuth credentials, tokens, provider callbacks, or client registration.
 * - No production API calls or OAuth records.
 * - All state transitions live in memory and are owned by this controller.
 */

export type McpAuthState =
  | 'needs_authorization'
  | 'reviewing'
  | 'awaiting_consent'
  | 'cancelled'
  | 'expired'
  | 'connected_activation_needed'
  | 'activating'
  | 'checking_access'
  | 'ready'
  | 'activation_failed'
  | 'access_failed';

export type ViewerMode = 'owner' | 'other_participant';
export type ActivationMode = 'reconnect' | 'restart';
export type EntrySource = 'chat' | 'template';
export type TemplateViewer = 'pat' | 'sam';

export interface PrototypeFaults {
  failActivation: boolean;
  failAccessCheck: boolean;
}

export interface PrototypeEventLogEntry {
  id: number;
  at: string;
  attemptId: string | null;
  kind: 'transition' | 'rejected' | 'action' | 'reset';
  summary: string;
}

export interface TemplateServerRequirement {
  id: string;
  name: string;
  endpoint: string;
  authHost: string;
  transport: string;
  scopes: string[];
  requiredPerUser: boolean;
}

export interface McpAuthFixture {
  projectName: string;
  threadName: string;
  agentName: string;
  harnessLabel: string;
  serverName: string;
  serverHost: string;
  signInHost: string;
  ownerName: string;
  ownerIdentity: string;
  teammateName: string;
  teammateIdentity: string;
  requestedScopes: string[];
  originalUserPrompt: string;
}

export const MCP_AUTH_FIXTURE: McpAuthFixture = {
  projectName: 'Platform project',
  threadName: 'release-planning',
  agentName: 'release-helper',
  harnessLabel: 'Claude Code (simulated)',
  serverName: 'Acme GitHub MCP (Simulated)',
  serverHost: 'mcp.acme-example.invalid',
  signInHost: 'auth.acme-example.invalid',
  ownerName: 'Pat',
  ownerIdentity: 'pat-demo@example.invalid',
  teammateName: 'Sam',
  teammateIdentity: 'sam-demo@example.invalid',
  requestedScopes: [
    'repo:read — Read pull requests and issues (simulated)',
    'metadata:read — Read repository metadata (simulated)',
  ],
  originalUserPrompt: 'Summarize the open pull requests for our release.',
};

export interface CallbackResult {
  accepted: boolean;
  reason: string;
}

export interface McpAuthSnapshot {
  state: McpAuthState;
  activeAttemptId: string | null;
  lastInvalidatedAttemptId: string | null;
  lastCompletedAttemptId: string | null;
  attemptCounter: number;
  viewerMode: ViewerMode;
  activationMode: ActivationMode;
  entrySource: EntrySource;
  faults: PrototypeFaults;
  postponed: boolean;
  continued: boolean;
  restartConfirmed: boolean;
  chatReturnPath: string;
  templateServers: TemplateServerRequirement[];
  templateViewer: TemplateViewer;
  hypotheticalSavedConnection: boolean;
  lastRejection: string | null;
  eventLog: PrototypeEventLogEntry[];
}

const DEFAULT_TEMPLATE_SERVERS: TemplateServerRequirement[] = [
  {
    id: 'acme-github-mcp',
    name: 'Acme GitHub MCP (Simulated)',
    endpoint: 'https://mcp.acme-example.invalid/mcp',
    authHost: 'auth.acme-example.invalid',
    transport: 'streamable-http',
    scopes: ['repo:read', 'metadata:read'],
    requiredPerUser: true,
  },
];

export class McpAuthPrototypeController {
  private _state: McpAuthState = 'needs_authorization';
  private _attemptCounter = 0;
  private _activeAttemptId: string | null = null;
  private _lastInvalidatedAttemptId: string | null = null;
  private _lastCompletedAttemptId: string | null = null;
  private _invalidatedAttempts = new Set<string>();
  private _completedAttempts = new Set<string>();
  private _viewerMode: ViewerMode = 'owner';
  private _activationMode: ActivationMode = 'reconnect';
  private _entrySource: EntrySource = 'chat';
  private _faults: PrototypeFaults = { failActivation: false, failAccessCheck: false };
  private _postponed = false;
  private _continued = false;
  private _restartConfirmed = false;
  private _chatReturnPath = '/chat';
  private _templateServers: TemplateServerRequirement[] = DEFAULT_TEMPLATE_SERVERS.map((s) => ({
    ...s,
    scopes: [...s.scopes],
  }));
  private _templateViewer: TemplateViewer = 'pat';
  private _hypotheticalSavedConnection = false;
  private _lastRejection: string | null = null;
  private _eventSeq = 0;
  private _eventLog: PrototypeEventLogEntry[] = [];
  private _listeners = new Set<() => void>();
  private _pendingTimers = new Set<ReturnType<typeof setTimeout>>();
  private _stepDelayMs: number;

  constructor(options?: { stepDelayMs?: number }) {
    this._stepDelayMs = options?.stepDelayMs ?? 320;
    this.log('action', null, 'Prototype scenario initialized in needs_authorization.');
  }

  subscribe(listener: () => void): () => void {
    this._listeners.add(listener);
    return () => {
      this._listeners.delete(listener);
    };
  }

  getSnapshot(): McpAuthSnapshot {
    return {
      state: this._state,
      activeAttemptId: this._activeAttemptId,
      lastInvalidatedAttemptId: this._lastInvalidatedAttemptId,
      lastCompletedAttemptId: this._lastCompletedAttemptId,
      attemptCounter: this._attemptCounter,
      viewerMode: this._viewerMode,
      activationMode: this._activationMode,
      entrySource: this._entrySource,
      faults: { ...this._faults },
      postponed: this._postponed,
      continued: this._continued,
      restartConfirmed: this._restartConfirmed,
      chatReturnPath: this._chatReturnPath,
      templateServers: this._templateServers.map((s) => ({ ...s, scopes: [...s.scopes] })),
      templateViewer: this._templateViewer,
      hypotheticalSavedConnection: this._hypotheticalSavedConnection,
      lastRejection: this._lastRejection,
      eventLog: [...this._eventLog],
    };
  }

  setChatReturnPath(path: string): void {
    if (!path || !path.startsWith('/chat')) return;
    if (this._chatReturnPath === path) return;
    this._chatReturnPath = path;
    this.emit();
  }

  setViewerMode(mode: ViewerMode): void {
    if (this._viewerMode === mode) return;
    this._viewerMode = mode;
    this.log(
      'action',
      this._activeAttemptId,
      `Illustrative viewer mode switched to ${mode === 'owner' ? 'Pat (intended owner)' : 'Sam (other participant)'}.`
    );
    this.emit();
  }

  setActivationMode(mode: ActivationMode): void {
    if (this._activationMode === mode) return;
    this._activationMode = mode;
    this._restartConfirmed = false;
    this.log(
      'action',
      this._activeAttemptId,
      `Activation mode set to ${mode === 'reconnect' ? 'Reconnect MCP' : 'Restart agent (requires confirmation)'}.`
    );
    this.emit();
  }

  setRestartConfirmed(confirmed: boolean): void {
    if (this._restartConfirmed === confirmed) return;
    this._restartConfirmed = confirmed;
    this.emit();
  }

  setFault(key: keyof PrototypeFaults, enabled: boolean): void {
    if (this._faults[key] === enabled) return;
    this._faults = { ...this._faults, [key]: enabled };
    this.log('action', this._activeAttemptId, `Fault toggle ${key} = ${enabled}.`);
    this.emit();
  }

  setEntrySource(source: EntrySource): void {
    if (this._entrySource === source) return;
    this._entrySource = source;
    this.emit();
  }

  setTemplateViewer(viewer: TemplateViewer): void {
    if (this._templateViewer === viewer) return;
    this._templateViewer = viewer;
    this.log(
      'action',
      this._activeAttemptId,
      `Template preview user switched to ${viewer === 'pat' ? 'Pat (template author)' : 'Sam (teammate)'}.`
    );
    this.emit();
  }

  addTemplateServer(server: TemplateServerRequirement): void {
    if (this._templateServers.some((s) => s.id === server.id)) return;
    this._templateServers = [...this._templateServers, { ...server, scopes: [...server.scopes] }];
    this.log(
      'action',
      this._activeAttemptId,
      `Added fictional template server requirement: ${server.name}.`
    );
    this.emit();
  }

  removeTemplateServer(id: string): void {
    if (id === 'acme-github-mcp') return;
    this._templateServers = this._templateServers.filter((s) => s.id !== id);
    this.log(
      'action',
      this._activeAttemptId,
      `Removed optional template server requirement: ${id}.`
    );
    this.emit();
  }

  /**
   * Enter the private review view from needs_authorization (or resume reviewing).
   */
  openReview(source: EntrySource = 'chat'): void {
    this._entrySource = source;
    this._postponed = false;
    this._lastRejection = null;
    if (this._state === 'needs_authorization') {
      const attemptId = this.createFreshAttempt();
      this._state = 'reviewing';
      this.log('transition', attemptId, `needs_authorization -> reviewing (${attemptId}).`);
      this.emit();
      return;
    }
    this.emit();
  }

  postponeFromChat(): void {
    this._postponed = true;
    this.log('action', this._activeAttemptId, 'User postponed from chat; pending state preserved.');
    this.emit();
  }

  /**
   * Transition reviewing -> awaiting_consent for the current attempt.
   */
  startConsent(): CallbackResult {
    if (this._state !== 'reviewing' || !this._activeAttemptId) {
      return this.reject(
        this._activeAttemptId,
        `Cannot start consent from state "${this._state}".`
      );
    }
    this._lastRejection = null;
    this._state = 'awaiting_consent';
    this.log(
      'transition',
      this._activeAttemptId,
      `reviewing -> awaiting_consent (${this._activeAttemptId}).`
    );
    this.emit();
    return { accepted: true, reason: 'Moved to awaiting_consent.' };
  }

  /**
   * Complete simulated provider consent for a specific attemptId.
   * Consent success alone NEVER reaches ready; it lands in connected_activation_needed.
   * Late, invalidated, or duplicate completions are rejected and cannot advance state.
   */
  completeConsent(attemptId: string): CallbackResult {
    if (!attemptId) {
      return this.reject(null, 'Missing attempt ID on simulated return.');
    }
    if (this._completedAttempts.has(attemptId)) {
      return this.reject(
        attemptId,
        `Duplicate completion for ${attemptId} ignored; active state (${this._state}) unchanged.`
      );
    }
    if (this._invalidatedAttempts.has(attemptId)) {
      return this.reject(
        attemptId,
        `Late completion for invalidated attempt ${attemptId} ignored; active attempt (${this._activeAttemptId ?? 'none'}) unchanged.`
      );
    }
    if (attemptId !== this._activeAttemptId) {
      return this.reject(
        attemptId,
        `Stale completion for ${attemptId} ignored; active attempt is ${this._activeAttemptId ?? 'none'}.`
      );
    }
    if (this._state !== 'awaiting_consent') {
      return this.reject(
        attemptId,
        `Completion for ${attemptId} rejected because current state is "${this._state}", not "awaiting_consent".`
      );
    }

    this._lastRejection = null;
    this._completedAttempts.add(attemptId);
    this._lastCompletedAttemptId = attemptId;
    this._state = 'connected_activation_needed';
    this._restartConfirmed = false;
    this._hypotheticalSavedConnection = true;
    this.log(
      'transition',
      attemptId,
      `awaiting_consent -> connected_activation_needed (${attemptId}). Consent alone does not mark ready.`
    );
    this.emit();
    return { accepted: true, reason: 'Consent recorded; activation still required.' };
  }

  /**
   * Cancel the current attempt from reviewing or awaiting_consent.
   * Invalidates the attempt so any later callback for it is rejected.
   */
  cancelConsent(attemptId?: string): CallbackResult {
    const target = attemptId ?? this._activeAttemptId;
    if (this._state !== 'reviewing' && this._state !== 'awaiting_consent') {
      return this.reject(target, `Cannot cancel consent from state "${this._state}".`);
    }
    if (target && target !== this._activeAttemptId) {
      return this.reject(target, `Cancel for non-active attempt ${target} ignored.`);
    }
    this._lastRejection = null;
    if (this._activeAttemptId) {
      this._invalidatedAttempts.add(this._activeAttemptId);
      this._lastInvalidatedAttemptId = this._activeAttemptId;
    }
    const prev = this._state;
    const oldId = this._activeAttemptId;
    this._state = 'cancelled';
    this.log('transition', oldId, `${prev} -> cancelled (${oldId} invalidated).`);
    this.emit();
    return { accepted: true, reason: 'Attempt cancelled and invalidated.' };
  }

  /**
   * Expire the current attempt from reviewing or awaiting_consent.
   * Invalidates the attempt so any later callback for it is rejected.
   */
  expireConsent(attemptId?: string): CallbackResult {
    const target = attemptId ?? this._activeAttemptId;
    if (this._state !== 'reviewing' && this._state !== 'awaiting_consent') {
      return this.reject(target, `Cannot expire consent from state "${this._state}".`);
    }
    if (target && target !== this._activeAttemptId) {
      return this.reject(target, `Expiry for non-active attempt ${target} ignored.`);
    }
    this._lastRejection = null;
    if (this._activeAttemptId) {
      this._invalidatedAttempts.add(this._activeAttemptId);
      this._lastInvalidatedAttemptId = this._activeAttemptId;
    }
    const prev = this._state;
    const oldId = this._activeAttemptId;
    this._state = 'expired';
    this.log('transition', oldId, `${prev} -> expired (${oldId} invalidated).`);
    this.emit();
    return { accepted: true, reason: 'Attempt expired and invalidated.' };
  }

  /**
   * Retry after cancellation or expiry by creating a fresh attempt.
   */
  retryAuthorization(): CallbackResult {
    if (
      this._state !== 'cancelled' &&
      this._state !== 'expired' &&
      this._state !== 'needs_authorization'
    ) {
      return this.reject(
        this._activeAttemptId,
        `Cannot start a fresh retry attempt from state "${this._state}".`
      );
    }
    this._lastRejection = null;
    const prev = this._state;
    const attemptId = this.createFreshAttempt();
    this._state = 'reviewing';
    this.log('transition', attemptId, `${prev} -> reviewing (fresh attempt ${attemptId}).`);
    this.emit();
    return { accepted: true, reason: `Fresh attempt ${attemptId} created.` };
  }

  /**
   * Begin simulated activation (reconnect MCP or confirmed restart agent).
   * After activation succeeds, runs the simulated authenticated access check.
   */
  startActivation(options?: { confirmedRestart?: boolean }): CallbackResult {
    if (this._state !== 'connected_activation_needed' && this._state !== 'activation_failed') {
      return this.reject(this._activeAttemptId, `Cannot activate from state "${this._state}".`);
    }
    const confirmed = options?.confirmedRestart ?? this._restartConfirmed;
    if (this._activationMode === 'restart' && !confirmed) {
      return this.reject(
        this._activeAttemptId,
        'Explicit restart confirmation is required before simulating an agent restart.'
      );
    }

    this._lastRejection = null;
    const prev = this._state;
    const attemptId = this._activeAttemptId;
    this._state = 'activating';
    this.log(
      'transition',
      attemptId,
      `${prev} -> activating (${this._activationMode === 'restart' ? 'simulated agent restart' : 'simulated MCP reconnect'}).`
    );
    this.emit();

    this.scheduleStep(() => {
      if (this._state !== 'activating' || this._activeAttemptId !== attemptId) return;
      if (this._faults.failActivation) {
        this._state = 'activation_failed';
        this.log(
          'transition',
          attemptId,
          'activating -> activation_failed (simulated activation error).'
        );
        this.emit();
        return;
      }
      this.runAccessCheck(attemptId);
    });

    return { accepted: true, reason: 'Activation started.' };
  }

  /**
   * Retry only the simulated access check from access_failed.
   */
  retryAccessCheck(): CallbackResult {
    if (this._state !== 'access_failed') {
      return this.reject(
        this._activeAttemptId,
        `Cannot retry access check from state "${this._state}".`
      );
    }
    this._lastRejection = null;
    this.runAccessCheck(this._activeAttemptId);
    return { accepted: true, reason: 'Retrying simulated access check.' };
  }

  /**
   * Explicit Continue request — only allowed in ready state.
   * Never auto-triggered on consent or activation.
   */
  continueRequest(): CallbackResult {
    if (this._state !== 'ready') {
      return this.reject(
        this._activeAttemptId,
        `Cannot continue request in state "${this._state}"; verified ready state is required.`
      );
    }
    if (this._continued) {
      return { accepted: true, reason: 'Already continued.' };
    }
    this._lastRejection = null;
    this._continued = true;
    this.log(
      'action',
      this._activeAttemptId,
      'User clicked explicit Continue request (simulated — no real agent task resumed).'
    );
    this.emit();
    return { accepted: true, reason: 'Simulated continuation recorded.' };
  }

  /**
   * Trigger a simulated late or duplicate callback against a previous/invalidated/completed attempt.
   */
  simulateLateOrDuplicateReturn(attemptId?: string): CallbackResult {
    const candidate =
      attemptId ?? this._lastInvalidatedAttemptId ?? this._lastCompletedAttemptId ?? 'att-stale-0';
    return this.completeConsent(candidate);
  }

  /**
   * The only other writer: resets the entire prototype scenario and clears all attempt state.
   */
  resetScenario(): void {
    this.clearTimers();
    this._state = 'needs_authorization';
    this._attemptCounter = 0;
    this._activeAttemptId = null;
    this._lastInvalidatedAttemptId = null;
    this._lastCompletedAttemptId = null;
    this._invalidatedAttempts.clear();
    this._completedAttempts.clear();
    this._viewerMode = 'owner';
    this._activationMode = 'reconnect';
    this._faults = { failActivation: false, failAccessCheck: false };
    this._postponed = false;
    this._continued = false;
    this._restartConfirmed = false;
    this._hypotheticalSavedConnection = false;
    this._templateViewer = 'pat';
    this._lastRejection = null;
    this._eventLog = [];
    this.log('reset', null, 'Scenario reset to needs_authorization; all attempt state cleared.');
    this.emit();
  }

  private runAccessCheck(attemptId: string | null): void {
    const prev = this._state;
    this._state = 'checking_access';
    this.log(
      'transition',
      attemptId,
      `${prev} -> checking_access (simulated harmless read-only check).`
    );
    this.emit();

    this.scheduleStep(() => {
      if (this._state !== 'checking_access' || this._activeAttemptId !== attemptId) return;
      if (this._faults.failAccessCheck) {
        this._state = 'access_failed';
        this.log(
          'transition',
          attemptId,
          'checking_access -> access_failed (account connected, but simulated access check failed).'
        );
        this.emit();
        return;
      }
      this._state = 'ready';
      this.log('transition', attemptId, 'checking_access -> ready (simulated access verified).');
      this.emit();
    });
  }

  private createFreshAttempt(): string {
    this._attemptCounter += 1;
    const id = `att-${this._attemptCounter}`;
    this._activeAttemptId = id;
    return id;
  }

  private reject(attemptId: string | null, reason: string): CallbackResult {
    this._lastRejection = reason;
    this.log('rejected', attemptId, reason);
    this.emit();
    return { accepted: false, reason };
  }

  private scheduleStep(fn: () => void): void {
    if (this._stepDelayMs <= 0) {
      fn();
      return;
    }
    const timer = setTimeout(() => {
      this._pendingTimers.delete(timer);
      fn();
    }, this._stepDelayMs);
    this._pendingTimers.add(timer);
  }

  private clearTimers(): void {
    for (const t of this._pendingTimers) {
      clearTimeout(t);
    }
    this._pendingTimers.clear();
  }

  private log(
    kind: PrototypeEventLogEntry['kind'],
    attemptId: string | null,
    summary: string
  ): void {
    this._eventSeq += 1;
    this._eventLog.push({
      id: this._eventSeq,
      at: new Date().toISOString().slice(11, 19) + ' UTC',
      attemptId,
      kind,
      summary,
    });
    if (this._eventLog.length > 40) {
      this._eventLog = this._eventLog.slice(-40);
    }
  }

  private emit(): void {
    for (const listener of this._listeners) {
      listener();
    }
  }
}

export const mcpAuthPrototype = new McpAuthPrototypeController();
