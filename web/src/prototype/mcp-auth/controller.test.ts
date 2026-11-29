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

import { describe, expect, it } from 'vitest';
import { McpAuthPrototypeController } from './controller.js';

describe('McpAuthPrototypeController', () => {
  it('completes the vertical slice without jumping straight from consent to ready', () => {
    const c = new McpAuthPrototypeController({ stepDelayMs: 0 });
    expect(c.getSnapshot().state).toBe('needs_authorization');

    c.openReview('chat');
    expect(c.getSnapshot().state).toBe('reviewing');
    const att1 = c.getSnapshot().activeAttemptId;
    expect(att1).toBe('att-1');

    expect(c.startConsent().accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('awaiting_consent');

    // Consent success alone cannot reach ready.
    expect(c.completeConsent(att1!).accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('connected_activation_needed');
    expect(c.continueRequest().accepted).toBe(false);

    // Activation runs simulated access check and reaches ready.
    expect(c.startActivation().accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('ready');
    expect(c.getSnapshot().continued).toBe(false);

    // Continue is explicit.
    expect(c.continueRequest().accepted).toBe(true);
    expect(c.getSnapshot().continued).toBe(true);
  });

  it('invalidates cancelled and expired attempts and rejects late or duplicate completions', () => {
    const c = new McpAuthPrototypeController({ stepDelayMs: 0 });
    c.openReview('chat');
    const att1 = c.getSnapshot().activeAttemptId!;
    c.startConsent();

    // Cancel invalidates att-1.
    expect(c.cancelConsent(att1).accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('cancelled');

    // Retry creates fresh attempt att-2.
    expect(c.retryAuthorization().accepted).toBe(true);
    const att2 = c.getSnapshot().activeAttemptId!;
    expect(att2).toBe('att-2');
    expect(c.getSnapshot().state).toBe('reviewing');
    c.startConsent();

    // Late completion for att-1 must not advance att-2.
    const lateRes = c.completeConsent(att1);
    expect(lateRes.accepted).toBe(false);
    expect(c.getSnapshot().state).toBe('awaiting_consent');
    expect(c.getSnapshot().activeAttemptId).toBe(att2);

    // Expire invalidates att-2.
    expect(c.expireConsent(att2).accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('expired');
    expect(c.completeConsent(att2).accepted).toBe(false);

    // Retry creates att-3 and completes it; duplicate completion for att-3 is rejected.
    expect(c.retryAuthorization().accepted).toBe(true);
    const att3 = c.getSnapshot().activeAttemptId!;
    expect(att3).toBe('att-3');
    c.startConsent();
    expect(c.completeConsent(att3).accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('connected_activation_needed');
    expect(c.completeConsent(att3).accepted).toBe(false);
    expect(c.getSnapshot().state).toBe('connected_activation_needed');
  });

  it('requires explicit confirmation in restart activation mode', () => {
    const c = new McpAuthPrototypeController({ stepDelayMs: 0 });
    c.setActivationMode('restart');
    c.openReview('chat');
    const att1 = c.getSnapshot().activeAttemptId!;
    c.startConsent();
    c.completeConsent(att1);

    expect(c.startActivation().accepted).toBe(false);
    expect(c.getSnapshot().state).toBe('connected_activation_needed');

    c.setRestartConfirmed(true);
    expect(c.startActivation().accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('ready');
  });

  it('handles activation_failed and access_failed deterministically and recovers on retry', () => {
    const c = new McpAuthPrototypeController({ stepDelayMs: 0 });
    c.setFault('failActivation', true);
    c.setFault('failAccessCheck', true);
    c.openReview('chat');
    const att1 = c.getSnapshot().activeAttemptId!;
    c.startConsent();
    c.completeConsent(att1);

    c.startActivation();
    expect(c.getSnapshot().state).toBe('activation_failed');

    // Clear activation fault; access check still fails.
    c.setFault('failActivation', false);
    c.startActivation();
    expect(c.getSnapshot().state).toBe('access_failed');
    expect(c.continueRequest().accepted).toBe(false);

    // Clear access fault; retry access check reaches ready.
    c.setFault('failAccessCheck', false);
    expect(c.retryAccessCheck().accepted).toBe(true);
    expect(c.getSnapshot().state).toBe('ready');
  });

  it('resets all attempt state cleanly via resetScenario', () => {
    const c = new McpAuthPrototypeController({ stepDelayMs: 0 });
    c.openReview('chat');
    c.startConsent();
    c.completeConsent('att-1');
    c.startActivation();
    c.continueRequest();
    expect(c.getSnapshot().state).toBe('ready');
    expect(c.getSnapshot().continued).toBe(true);

    c.resetScenario();
    const s = c.getSnapshot();
    expect(s.state).toBe('needs_authorization');
    expect(s.activeAttemptId).toBeNull();
    expect(s.attemptCounter).toBe(0);
    expect(s.continued).toBe(false);
    expect(s.viewerMode).toBe('owner');
  });
});
