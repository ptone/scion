// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !no_sqlite

package triggerhandlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerAutoPause_CreatorAndTargetDeleted verifies Stage 1 §5.6:
//   - deleting a user pauses all active triggers whose recorded authority is
//     that user across projects with creator_deleted;
//   - deleting an agent pauses active triggers whose recorded authority is
//     that agent with creator_deleted;
//   - deleting a message target agent pauses active triggers (including
//     cross-project triggers) whose action_payload.agentId matches with
//     target_deleted;
//   - a self-targeted trigger authored by the deleted agent records
//     target_deleted (target pause runs before creator pause).
func TestTriggerAutoPause_CreatorAndTargetDeleted(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	mkEndpoint := func(projectID, ownerKind, ownerID, name string) *store.WebhookEndpoint {
		t.Helper()
		ep := &store.WebhookEndpoint{
			ID:                  api.NewUUID(),
			ProjectID:           projectID,
			Name:                name,
			OwnerPrincipalKind:  ownerKind,
			OwnerPrincipalID:    ownerID,
			OwnerCredentialKind: store.InitiatorCredentialKindSession,
			SecretVersion:       1,
			SignatureMode:       store.WebhookSignatureModeScionV1,
			Status:              store.WebhookEndpointStatusActive,
			CreatedBy:           ownerID,
		}
		require.NoError(t, f.store.CreateWebhookEndpoint(ctx, ep))
		return ep
	}

	mkTrigger := func(projectID, epID, name, authorKind, authorID, targetAgentID, targetSlug string) *store.Trigger {
		t.Helper()
		credKind := store.InitiatorCredentialKindSession
		if authorKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetAgentID + `","agentName":"` + targetSlug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedBy:      authorID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  authorKind,
				InitiatorPrincipalID:    authorID,
				InitiatorCredentialKind: credKind,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, f.store.CreateTrigger(ctx, tr))
		return tr
	}

	epMain := mkEndpoint(f.projectID, store.DelegationPrincipalUser, f.owner.ID, "ep-main")
	epOther := mkEndpoint(f.otherProjID, store.DelegationPrincipalUser, f.owner.ID, "ep-other")

	// 1. User delete pauses authored triggers across both projects with creator_deleted.
	trUserMain := mkTrigger(f.projectID, epMain.ID, "tr-user-main", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
	trUserOther := mkTrigger(f.otherProjID, epOther.ID, "tr-user-other", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
	trOwnerUnaffected := mkTrigger(f.projectID, epMain.ID, "tr-owner-keep", store.DelegationPrincipalUser, f.owner.ID, f.targetAgent.ID, f.targetAgent.Slug)

	f.svc.PauseTriggersAuthoredByUser(ctx, f.memberAuth.ID())

	for _, id := range []string{trUserMain.ID, trUserOther.ID} {
		got, err := f.store.GetTrigger(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, got.Status)
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, got.StatusReason)
	}
	gotOwner, err := f.store.GetTrigger(ctx, trOwnerUnaffected.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotOwner.Status)

	// 2. Agent delete: target pause runs before creator pause, so:
	//    - a trigger targeting agentA (same-project and cross-project) -> target_deleted
	//    - a self-targeted trigger authored by agentA targeting agentA -> target_deleted
	//    - a trigger authored by agentA targeting another agent -> creator_deleted
	//    - an unrelated trigger -> stays active.
	trTargetSame := mkTrigger(f.projectID, epMain.ID, "tr-target-same", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)
	trTargetCross := mkTrigger(f.otherProjID, epOther.ID, "tr-target-cross", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)
	trSelfTargeted := mkTrigger(f.projectID, epMain.ID, "tr-self-targeted", store.DelegationPrincipalAgent, f.agentA.ID, f.agentA.ID, f.agentA.Slug)
	trAuthoredByA := mkTrigger(f.projectID, epMain.ID, "tr-authored-by-a", store.DelegationPrincipalAgent, f.agentA.ID, f.targetAgent.ID, f.targetAgent.Slug)
	trUnrelated := mkTrigger(f.projectID, epMain.ID, "tr-unrelated", store.DelegationPrincipalUser, f.owner.ID, f.agentB.ID, f.agentB.Slug)

	// Mirror agent_delete_engine.go tailStep order: target pause then creator pause.
	f.svc.PauseTriggersTargetingAgent(ctx, f.agentA)
	f.svc.PauseTriggersAuthoredByAgent(ctx, f.agentA)

	for _, id := range []string{trTargetSame.ID, trTargetCross.ID, trSelfTargeted.ID} {
		got, err := f.store.GetTrigger(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, got.Status, "trigger %s", id)
		assert.Equal(t, store.TriggerStatusReasonTargetDeleted, got.StatusReason, "trigger %s", id)
	}
	gotAuthored, err := f.store.GetTrigger(ctx, trAuthoredByA.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotAuthored.Status)
	assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotAuthored.StatusReason)

	gotUnrelated, err := f.store.GetTrigger(ctx, trUnrelated.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotUnrelated.Status)
}

type triggerPauseLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]any
}

type triggerPauseLogHandler struct {
	mu      sync.Mutex
	records []triggerPauseLogRecord
}

func (h *triggerPauseLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *triggerPauseLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, triggerPauseLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *triggerPauseLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *triggerPauseLogHandler) WithGroup(_ string) slog.Handler          { return h }

func (h *triggerPauseLogHandler) warnsWithTriggerID(triggerID string) []triggerPauseLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []triggerPauseLogRecord
	for _, r := range h.records {
		if r.Level == slog.LevelWarn && r.Attrs["trigger_id"] == triggerID {
			out = append(out, r)
		}
	}
	return out
}

// TestTriggerAutoPause_ConflictRetryOracles verifies LOW-1 (§11.3) for both
// PauseTriggersWithAuthority and PauseTriggersTargetingAgent:
//   - concurrent metadata-only edit -> CAS retry lands the pause (kills mutant "no retry on conflict");
//   - concurrent re-attribution to a live principal (WithAuthority) or retargeting away
//     from the deleted agent (TargetingAgent) -> skipped silently;
//   - concurrent delete (ErrNotFound on update or on re-read) -> skipped silently;
//   - retry bound exhausted (3 consecutive ErrRevisionConflict) -> Warn log with trigger_id.
func TestTriggerAutoPause_ConflictRetryOracles(t *testing.T) {
	var (
		hook     *hubstorefakes.HookStore
		rawStore store.Store
	)
	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		hook = h
		rawStore = h.Store
	}))
	require.NotNil(t, hook)
	require.NotNil(t, rawStore)
	ctx := context.Background()

	ep := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.projectID,
		Name:                "ep-conflict-retry",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, rawStore.CreateWebhookEndpoint(ctx, ep))

	mkTrigger := func(name, authorKind, authorID, targetID, targetSlug string) *store.Trigger {
		t.Helper()
		credKind := store.InitiatorCredentialKindSession
		if authorKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       ep.ID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","agentName":"` + targetSlug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedBy:      authorID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  authorKind,
				InitiatorPrincipalID:    authorID,
				InitiatorCredentialKind: credKind,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		return tr
	}

	t.Run("pauseTriggersWithAuthority", func(t *testing.T) {
		trMeta := mkTrigger("auth-meta-edit", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
		trReattr := mkTrigger("auth-reattr", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
		trDelUpdate := mkTrigger("auth-del-update", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
		trDelReread := mkTrigger("auth-del-reread", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)
		trExhaust := mkTrigger("auth-exhaust", store.DelegationPrincipalUser, f.memberAuth.ID(), f.targetAgent.ID, f.targetAgent.Slug)

		attempts := map[string]int{}
		hook.OnUpdateTrigger = func(callCtx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
			attempts[tr.ID]++
			n := attempts[tr.ID]
			switch tr.ID {
			case trMeta.ID:
				if n == 1 {
					// Simulate concurrent metadata-only edit before CAS lands.
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					cur.Description = "concurrent-meta-edit"
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
				}
			case trReattr.ID:
				if n == 1 {
					// Simulate concurrent re-attribution to live principal (f.owner).
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					liveAttr := store.InitiatorAttribution{
						AttributionVersion:      1,
						InitiatorPrincipalKind:  store.DelegationPrincipalUser,
						InitiatorPrincipalID:    f.owner.ID,
						InitiatorCredentialKind: store.InitiatorCredentialKindSession,
						AuthorizationRevision:   cur.AuthorizationRevision + 1,
					}
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{}, cur.Revision, &liveAttr))
				}
			case trDelUpdate.ID:
				if n == 1 {
					require.NoError(t, rawStore.DeleteTrigger(callCtx, tr.ID, 0))
				}
			case trDelReread.ID:
				if n == 1 {
					// Return ErrRevisionConflict and delete row so re-read sees ErrNotFound.
					require.NoError(t, rawStore.DeleteTrigger(callCtx, tr.ID, 0))
					return store.ErrRevisionConflict
				}
			case trExhaust.ID:
				// Every attempt hits a concurrent metadata edit -> exhausts bound of 3.
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.Description = "concurrent-edit-" + string(rune('0'+n))
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
			return rawStore.UpdateTrigger(callCtx, tr, fields, expectedRev, attr)
		}
		defer func() { hook.OnUpdateTrigger = nil }()

		logHandler := &triggerPauseLogHandler{}
		log := slog.New(logHandler)
		f.svc.PauseTriggersWithAuthority(ctx, f.projectID,
			store.ScheduleAuthorityPrincipal{Kind: store.DelegationPrincipalUser, ID: f.memberAuth.ID()}, log)

		// 1. Metadata-only edit: pause landed on retry (attempt 2), preserving edit.
		assert.Equal(t, 2, attempts[trMeta.ID], "metadata-only conflict must retry and succeed on attempt 2")
		gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotMeta.Status)
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotMeta.StatusReason)
		assert.Equal(t, "concurrent-meta-edit", gotMeta.Description)
		assert.Equal(t, int64(3), gotMeta.Revision)
		assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

		// 2. Re-attributed to live principal: skipped after re-read (1 attempt), stays active, no Warn.
		assert.Equal(t, 1, attempts[trReattr.ID])
		gotReattr, err := rawStore.GetTrigger(ctx, trReattr.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, gotReattr.Status)
		assert.Equal(t, f.owner.ID, gotReattr.InitiatorPrincipalID)
		assert.Empty(t, logHandler.warnsWithTriggerID(trReattr.ID))

		// 3. Deleted concurrently (ErrNotFound on update or on re-read): skipped silently, no Warn.
		assert.Equal(t, 1, attempts[trDelUpdate.ID])
		assert.Equal(t, 1, attempts[trDelReread.ID])
		assert.Empty(t, logHandler.warnsWithTriggerID(trDelUpdate.ID))
		assert.Empty(t, logHandler.warnsWithTriggerID(trDelReread.ID))

		// 4. Exhausted retry bound (3 attempts): Warn logged with trigger_id, stays active.
		assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
		gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, gotExhaust.Status)
		require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID),
			"exhausting retry bound must log a Warn with trigger_id")
	})

	t.Run("pauseTriggersTargetingAgent", func(t *testing.T) {
		trMeta := mkTrigger("tgt-meta-edit", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)
		trRetarget := mkTrigger("tgt-retarget", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)
		trDeleted := mkTrigger("tgt-deleted", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)
		trExhaust := mkTrigger("tgt-exhaust", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug)

		attempts := map[string]int{}
		hook.OnUpdateTrigger = func(callCtx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
			attempts[tr.ID]++
			n := attempts[tr.ID]
			switch tr.ID {
			case trMeta.ID:
				if n == 1 {
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					cur.Description = "concurrent-target-meta"
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
				}
			case trRetarget.ID:
				if n == 1 {
					// Simulate concurrent retargeting to f.agentB.
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					payload, mErr := json.Marshal(firepayload.MessageEventPayload{
						AgentID:   f.agentB.ID,
						AgentName: f.agentB.Slug,
						Message:   "retargeted",
					})
					require.NoError(t, mErr)
					cur.Actions = []store.TriggerAction{{
						Type:    store.TriggerActionMessage,
						Payload: string(payload),
					}}
					cur.ActionType = ""
					cur.ActionPayload = ""
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Actions: true}, cur.Revision, nil))
				}
			case trDeleted.ID:
				if n == 1 {
					require.NoError(t, rawStore.DeleteTrigger(callCtx, tr.ID, 0))
					return store.ErrRevisionConflict
				}
			case trExhaust.ID:
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.Description = "concurrent-tgt-edit-" + string(rune('0'+n))
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
			return rawStore.UpdateTrigger(callCtx, tr, fields, expectedRev, attr)
		}
		defer func() { hook.OnUpdateTrigger = nil }()

		logHandler := &triggerPauseLogHandler{}
		prevLog := f.deps.logger
		f.deps.logger = slog.New(logHandler)
		defer func() { f.deps.logger = prevLog }()

		f.svc.PauseTriggersTargetingAgent(ctx, f.agentA)

		// 1. Metadata-only edit: pause landed on retry (attempt 2).
		assert.Equal(t, 2, attempts[trMeta.ID], "metadata-only conflict must retry and succeed on attempt 2")
		gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotMeta.Status)
		assert.Equal(t, store.TriggerStatusReasonTargetDeleted, gotMeta.StatusReason)
		assert.Equal(t, "concurrent-target-meta", gotMeta.Description)
		assert.Equal(t, int64(3), gotMeta.Revision)
		assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

		// 2. Retargeted away from deleted agent: skipped after re-read, stays active, no Warn.
		assert.Equal(t, 1, attempts[trRetarget.ID])
		gotRetarget, err := rawStore.GetTrigger(ctx, trRetarget.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, gotRetarget.Status)
		assert.Empty(t, logHandler.warnsWithTriggerID(trRetarget.ID))

		// 3. Deleted concurrently: skipped silently, no Warn.
		assert.Equal(t, 1, attempts[trDeleted.ID])
		assert.Empty(t, logHandler.warnsWithTriggerID(trDeleted.ID))

		// 4. Exhausted retry bound (3 attempts): Warn logged with trigger_id, stays active.
		assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
		gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusActive, gotExhaust.Status)
		require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID),
			"exhausting retry bound must log a Warn with trigger_id")
	})
}

func (h *triggerPauseLogHandler) infosWithMessage(msg string) []triggerPauseLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []triggerPauseLogRecord
	for _, r := range h.records {
		if r.Level == slog.LevelInfo && r.Message == msg {
			out = append(out, r)
		}
	}
	return out
}

// TestPauseTriggersAuthoredByAgent_ReReasonsPRClosed verifies P3.5 for the
// authority deletion cascade:
//   - a paused(pr_closed) trigger authored by the deleted agent is re-reasoned
//     to creator_deleted;
//   - a user-paused (empty reason) and a paused(source_deleted) trigger by the
//     same author are left unchanged (status, reason, revision);
//   - active triggers by the same author still pause with creator_deleted;
//   - the summary log line reports re_reasoned_pr_closed;
//   - revision CAS conflicts during the pr_closed pass retry on metadata edits,
//     skip when stillMatches no longer holds, and log Warn when exhausted.
func TestPauseTriggersAuthoredByAgent_ReReasonsPRClosed(t *testing.T) {
	var (
		hook     *hubstorefakes.HookStore
		rawStore store.Store
	)
	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		hook = h
		rawStore = h.Store
	}))
	require.NotNil(t, hook)
	require.NotNil(t, rawStore)
	ctx := context.Background()

	ep := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.projectID,
		Name:                "ep-author-rereason",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, rawStore.CreateWebhookEndpoint(ctx, ep))

	mkTrigger := func(name, authorKind, authorID, status, reason string) *store.Trigger {
		t.Helper()
		credKind := store.InitiatorCredentialKindSession
		if authorKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      f.projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       ep.ID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + f.targetAgent.ID + `","agentName":"` + f.targetAgent.Slug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         status,
			StatusReason:   reason,
			CreatedBy:      authorID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  authorKind,
				InitiatorPrincipalID:    authorID,
				InitiatorCredentialKind: credKind,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		got, err := rawStore.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		return got
	}

	t.Run("re-reasons pr_closed and preserves user-paused and source_deleted", func(t *testing.T) {
		trPRClosed := mkTrigger("auth-pr-closed", store.DelegationPrincipalAgent, f.agentA.ID, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trUserPaused := mkTrigger("auth-user-paused", store.DelegationPrincipalAgent, f.agentA.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone)
		trSourceDeleted := mkTrigger("auth-source-deleted", store.DelegationPrincipalAgent, f.agentA.ID, store.TriggerStatusPaused, store.TriggerStatusReasonSourceDeleted)
		trActive := mkTrigger("auth-active", store.DelegationPrincipalAgent, f.agentA.ID, store.TriggerStatusActive, store.TriggerStatusReasonNone)
		trOtherAuthorPRClosed := mkTrigger("auth-other-pr-closed", store.DelegationPrincipalUser, f.owner.ID, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)

		logHandler := &triggerPauseLogHandler{}
		prevLog := f.deps.logger
		f.deps.logger = slog.New(logHandler)
		defer func() { f.deps.logger = prevLog }()

		f.svc.PauseTriggersAuthoredByAgent(ctx, f.agentA)

		gotPRClosed, err := rawStore.GetTrigger(ctx, trPRClosed.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotPRClosed.Status)
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotPRClosed.StatusReason)

		gotActive, err := rawStore.GetTrigger(ctx, trActive.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotActive.Status)
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotActive.StatusReason)

		for _, tc := range []struct {
			label string
			orig  *store.Trigger
		}{
			{"user-paused trigger", trUserPaused},
			{"source_deleted trigger", trSourceDeleted},
			{"other author's pr_closed trigger", trOtherAuthorPRClosed},
		} {
			got, gErr := rawStore.GetTrigger(ctx, tc.orig.ID)
			require.NoError(t, gErr, tc.label)
			assert.Equal(t, tc.orig.Status, got.Status, tc.label)
			assert.Equal(t, tc.orig.StatusReason, got.StatusReason, tc.label)
			assert.Equal(t, tc.orig.Revision, got.Revision, "%s must not be modified", tc.label)
		}

		infos := logHandler.infosWithMessage("Paused triggers whose authority is a deleted principal")
		require.Len(t, infos, 1)
		assert.Equal(t, int64(1), infos[0].Attrs["paused"])
		assert.Equal(t, int64(1), infos[0].Attrs["re_reasoned_pr_closed"])
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, infos[0].Attrs["status_reason"])
	})

	t.Run("CAS conflict path on pr_closed re-reasoning", func(t *testing.T) {
		trMeta := mkTrigger("auth-pr-cas-meta", store.DelegationPrincipalAgent, f.agentB.ID, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trUserPauseRace := mkTrigger("auth-pr-cas-user-pause", store.DelegationPrincipalAgent, f.agentB.ID, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trExhaust := mkTrigger("auth-pr-cas-exhaust", store.DelegationPrincipalAgent, f.agentB.ID, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)

		attempts := map[string]int{}
		hook.OnUpdateTrigger = func(callCtx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
			attempts[tr.ID]++
			n := attempts[tr.ID]
			switch tr.ID {
			case trMeta.ID:
				if n == 1 {
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					cur.Description = "concurrent-pr-meta"
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
				}
			case trUserPauseRace.ID:
				if n == 1 {
					// Concurrent user pause clears pr_closed reason -> stillMatches becomes false.
					_, uErr := rawStore.UpdateTriggerStatus(callCtx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, expectedRev)
					require.NoError(t, uErr)
				}
			case trExhaust.ID:
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.Description = "concurrent-pr-exhaust-" + string(rune('0'+n))
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
			return rawStore.UpdateTrigger(callCtx, tr, fields, expectedRev, attr)
		}
		defer func() { hook.OnUpdateTrigger = nil }()

		logHandler := &triggerPauseLogHandler{}
		prevLog := f.deps.logger
		f.deps.logger = slog.New(logHandler)
		defer func() { f.deps.logger = prevLog }()

		f.svc.PauseTriggersAuthoredByAgent(ctx, f.agentB)

		assert.Equal(t, 2, attempts[trMeta.ID], "metadata conflict must retry and succeed on attempt 2")
		gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotMeta.Status)
		assert.Equal(t, store.TriggerStatusReasonCreatorDeleted, gotMeta.StatusReason)
		assert.Equal(t, "concurrent-pr-meta", gotMeta.Description)
		assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

		assert.Equal(t, 1, attempts[trUserPauseRace.ID], "reason changed away from pr_closed must skip after re-read")
		gotRace, err := rawStore.GetTrigger(ctx, trUserPauseRace.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotRace.Status)
		assert.Equal(t, store.TriggerStatusReasonNone, gotRace.StatusReason)
		assert.Empty(t, logHandler.warnsWithTriggerID(trUserPauseRace.ID))

		assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
		gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusReasonPRClosed, gotExhaust.StatusReason)
		require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID))
	})
}

// TestPauseTriggersTargetingAgent_ReReasonsPRClosed verifies P3.5 for the
// target deletion cascade:
//   - a paused(pr_closed) trigger targeting the deleted agent (same-project and
//     cross-project) is re-reasoned to target_deleted;
//   - a self-targeted pr_closed trigger ends target_deleted when target cascade
//     runs before authority cascade;
//   - a user-paused (empty reason) and a paused(source_deleted) trigger
//     targeting the same agent are left unchanged (status, reason, revision);
//   - active triggers targeting the same agent still pause with target_deleted;
//   - the summary log line reports re_reasoned_pr_closed;
//   - revision CAS conflicts during the pr_closed pass retry on metadata edits,
//     skip when stillMatches no longer holds, and log Warn when exhausted.
func TestPauseTriggersTargetingAgent_ReReasonsPRClosed(t *testing.T) {
	var (
		hook     *hubstorefakes.HookStore
		rawStore store.Store
	)
	f := setupTriggersTestFixture(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		hook = h
		rawStore = h.Store
	}))
	require.NotNil(t, hook)
	require.NotNil(t, rawStore)
	ctx := context.Background()

	epMain := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.projectID,
		Name:                "ep-target-rereason-main",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, rawStore.CreateWebhookEndpoint(ctx, epMain))

	epOther := &store.WebhookEndpoint{
		ID:                  api.NewUUID(),
		ProjectID:           f.otherProjID,
		Name:                "ep-target-rereason-other",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    f.owner.ID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedBy:           f.owner.ID,
	}
	require.NoError(t, rawStore.CreateWebhookEndpoint(ctx, epOther))

	mkTrigger := func(projectID, epID, name, authorKind, authorID, targetID, targetSlug, status, reason string) *store.Trigger {
		t.Helper()
		credKind := store.InitiatorCredentialKindSession
		if authorKind == store.DelegationPrincipalAgent {
			credKind = store.InitiatorCredentialKindAgent
		}
		tr := &store.Trigger{
			ID:             api.NewUUID(),
			ProjectID:      projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       epID,
			MatchTypes:     []string{"webhook.received"},
			MatchDialect:   store.TriggerDialectCEL,
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","agentName":"` + targetSlug + `","message":"hi"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         status,
			StatusReason:   reason,
			CreatedBy:      authorID,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  authorKind,
				InitiatorPrincipalID:    authorID,
				InitiatorCredentialKind: credKind,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Version: 1,
				Kind:    store.EffectCeilingPrincipal,
			},
		}
		require.NoError(t, rawStore.CreateTrigger(ctx, tr))
		got, err := rawStore.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		return got
	}

	t.Run("re-reasons pr_closed, self-targeted ends target_deleted, preserves user-paused and source_deleted", func(t *testing.T) {
		trPRClosedSame := mkTrigger(f.projectID, epMain.ID, "tgt-pr-closed-same", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trPRClosedCross := mkTrigger(f.otherProjID, epOther.ID, "tgt-pr-closed-cross", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trSelfPRClosed := mkTrigger(f.projectID, epMain.ID, "tgt-self-pr-closed", store.DelegationPrincipalAgent, f.agentA.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trUserPaused := mkTrigger(f.projectID, epMain.ID, "tgt-user-paused", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonNone)
		trSourceDeleted := mkTrigger(f.projectID, epMain.ID, "tgt-source-deleted", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonSourceDeleted)
		trActive := mkTrigger(f.projectID, epMain.ID, "tgt-active", store.DelegationPrincipalUser, f.owner.ID, f.agentA.ID, f.agentA.Slug, store.TriggerStatusActive, store.TriggerStatusReasonNone)
		trOtherTargetPRClosed := mkTrigger(f.projectID, epMain.ID, "tgt-other-pr-closed", store.DelegationPrincipalUser, f.owner.ID, f.targetAgent.ID, f.targetAgent.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)

		logHandler := &triggerPauseLogHandler{}
		prevLog := f.deps.logger
		f.deps.logger = slog.New(logHandler)
		defer func() { f.deps.logger = prevLog }()

		// Run in production cascade order: target pause before authority pause.
		f.svc.PauseTriggersTargetingAgent(ctx, f.agentA)
		f.svc.PauseTriggersAuthoredByAgent(ctx, f.agentA)

		for _, tc := range []struct {
			label string
			id    string
		}{
			{"same-project pr_closed trigger", trPRClosedSame.ID},
			{"cross-project pr_closed trigger", trPRClosedCross.ID},
			{"self-targeted pr_closed trigger", trSelfPRClosed.ID},
			{"active trigger", trActive.ID},
		} {
			got, gErr := rawStore.GetTrigger(ctx, tc.id)
			require.NoError(t, gErr, tc.label)
			assert.Equal(t, store.TriggerStatusPaused, got.Status, tc.label)
			assert.Equal(t, store.TriggerStatusReasonTargetDeleted, got.StatusReason, tc.label)
		}

		for _, tc := range []struct {
			label string
			orig  *store.Trigger
		}{
			{"user-paused trigger", trUserPaused},
			{"source_deleted trigger", trSourceDeleted},
			{"other target's pr_closed trigger", trOtherTargetPRClosed},
		} {
			got, gErr := rawStore.GetTrigger(ctx, tc.orig.ID)
			require.NoError(t, gErr, tc.label)
			assert.Equal(t, tc.orig.Status, got.Status, tc.label)
			assert.Equal(t, tc.orig.StatusReason, got.StatusReason, tc.label)
			assert.Equal(t, tc.orig.Revision, got.Revision, "%s must not be modified", tc.label)
		}

		infos := logHandler.infosWithMessage("Paused triggers targeting deleted agent")
		require.Len(t, infos, 1)
		assert.Equal(t, int64(1), infos[0].Attrs["paused"])
		assert.Equal(t, int64(3), infos[0].Attrs["re_reasoned_pr_closed"])
		assert.Equal(t, store.TriggerStatusReasonTargetDeleted, infos[0].Attrs["status_reason"])
	})

	t.Run("CAS conflict path on pr_closed re-reasoning", func(t *testing.T) {
		trMeta := mkTrigger(f.projectID, epMain.ID, "tgt-pr-cas-meta", store.DelegationPrincipalUser, f.owner.ID, f.agentB.ID, f.agentB.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trSourceDelRace := mkTrigger(f.projectID, epMain.ID, "tgt-pr-cas-source-del", store.DelegationPrincipalUser, f.owner.ID, f.agentB.ID, f.agentB.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)
		trExhaust := mkTrigger(f.projectID, epMain.ID, "tgt-pr-cas-exhaust", store.DelegationPrincipalUser, f.owner.ID, f.agentB.ID, f.agentB.Slug, store.TriggerStatusPaused, store.TriggerStatusReasonPRClosed)

		attempts := map[string]int{}
		hook.OnUpdateTrigger = func(callCtx context.Context, tr *store.Trigger, fields store.TriggerFieldMask, expectedRev int64, attr *store.InitiatorAttribution) error {
			attempts[tr.ID]++
			n := attempts[tr.ID]
			switch tr.ID {
			case trMeta.ID:
				if n == 1 {
					cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
					require.NoError(t, gErr)
					cur.Description = "concurrent-tgt-pr-meta"
					require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
				}
			case trSourceDelRace.ID:
				if n == 1 {
					// Concurrent update changes reason to source_deleted -> stillMatches becomes false.
					_, uErr := rawStore.UpdateTriggerStatus(callCtx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonSourceDeleted, expectedRev)
					require.NoError(t, uErr)
				}
			case trExhaust.ID:
				cur, gErr := rawStore.GetTrigger(callCtx, tr.ID)
				require.NoError(t, gErr)
				cur.Description = "concurrent-tgt-pr-exhaust-" + string(rune('0'+n))
				require.NoError(t, rawStore.UpdateTrigger(callCtx, cur, store.TriggerFieldMask{Description: true}, cur.Revision, nil))
			}
			return rawStore.UpdateTrigger(callCtx, tr, fields, expectedRev, attr)
		}
		defer func() { hook.OnUpdateTrigger = nil }()

		logHandler := &triggerPauseLogHandler{}
		prevLog := f.deps.logger
		f.deps.logger = slog.New(logHandler)
		defer func() { f.deps.logger = prevLog }()

		f.svc.PauseTriggersTargetingAgent(ctx, f.agentB)

		assert.Equal(t, 2, attempts[trMeta.ID], "metadata conflict must retry and succeed on attempt 2")
		gotMeta, err := rawStore.GetTrigger(ctx, trMeta.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotMeta.Status)
		assert.Equal(t, store.TriggerStatusReasonTargetDeleted, gotMeta.StatusReason)
		assert.Equal(t, "concurrent-tgt-pr-meta", gotMeta.Description)
		assert.Empty(t, logHandler.warnsWithTriggerID(trMeta.ID))

		assert.Equal(t, 1, attempts[trSourceDelRace.ID], "reason changed away from pr_closed must skip after re-read")
		gotRace, err := rawStore.GetTrigger(ctx, trSourceDelRace.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusPaused, gotRace.Status)
		assert.Equal(t, store.TriggerStatusReasonSourceDeleted, gotRace.StatusReason)
		assert.Empty(t, logHandler.warnsWithTriggerID(trSourceDelRace.ID))

		assert.Equal(t, TriggerAutoPauseMaxAttempts, attempts[trExhaust.ID])
		gotExhaust, err := rawStore.GetTrigger(ctx, trExhaust.ID)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerStatusReasonPRClosed, gotExhaust.StatusReason)
		require.NotEmpty(t, logHandler.warnsWithTriggerID(trExhaust.ID))
	})
}
