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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setNoWakeTestExperiments(t *testing.T, srv *Server, idleSuspend, messageNoWake bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.IdleSuspend:
			e.Default = idleSuspend
		case experiments.MessageNoWake:
			e.Default = messageNoWake
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, idleSuspend, srv.experimentEnabled(experiments.IdleSuspend))
	require.Equal(t, messageNoWake, srv.experimentEnabled(experiments.MessageNoWake))
}

func noWakeSuspendAgent(t *testing.T, s store.Store, agent *store.Agent, reason state.SuspendReason) {
	t.Helper()
	require.NoError(t, s.UpdateAgentStatus(context.Background(), agent.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseSuspended), SuspendReason: string(reason),
	}))
	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	*agent = *got
}

func noWakeReadyOnStart(t *testing.T, s store.Store, agentID string) {
	t.Helper()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() { close(done); wg.Wait() })
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			a, err := s.GetAgent(context.Background(), agentID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = s.UpdateAgentStatus(context.Background(), agentID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning), Activity: "idle",
				})
			}
		}
	}()
}

func noWakeFixture(t *testing.T, reason state.SuspendReason, noWakeExp bool) (*Server, store.Store, *store.Agent, *store.Agent, *wakeTrackingDispatcher) {
	t.Helper()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseRunning))
	if target.RunID == "" {
		runID := api.NewUUID()
		_, err := s.SetAgentRunID(context.Background(), target.ID, runID, nil)
		require.NoError(t, err)
		target.RunID = runID
	}
	setNoWakeTestExperiments(t, srv, true, noWakeExp)
	if reason != "" {
		noWakeSuspendAgent(t, s, target, reason)
	}
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	t.Cleanup(func() { srv.autoWakeWork.wg.Wait() })
	return srv, s, sender, target, disp
}

func doAgentPostJSON(t *testing.T, srv *Server, sender *store.Agent, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	token, err := srv.GenerateAgentToken(
		sender.ID, sender.ProjectID, nil, AgentRoleFull, nil,
	)
	require.NoError(t, err)
	req.Header.Set("X-Scion-Agent-Token", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestMessageNoWake_ExperimentOffRejects(t *testing.T) {
	t.Run("user message endpoint returns 400 experiment_disabled", func(t *testing.T) {
		srv, s, _, target, disp := noWakeFixture(t, state.SuspendReasonIdle, false)

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "FYI notice"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeExperimentDisabled)
		assert.Empty(t, disp.getStartCalls())
		assert.Empty(t, disp.getMessageCalls())

		got, err := s.GetAgent(context.Background(), target.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseSuspended), got.Phase)
	})

	t.Run("agent outbound-message endpoint returns 400 experiment_disabled", func(t *testing.T) {
		srv, _, sender, target, disp := noWakeFixture(t, state.SuspendReasonIdle, false)

		rec := doAgentPostJSON(t, srv, sender,
			"/api/v1/projects/"+sender.ProjectID+"/agents/"+sender.ID+"/outbound-message",
			map[string]any{
				"recipient": "agent:" + target.Slug,
				"msg":       "FYI notice",
				"type":      "instruction",
				"no_wake":   true,
			})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeExperimentDisabled)
		assert.Empty(t, disp.getStartCalls())
	})
}

func TestMessageNoWake_RejectsWakeConflict(t *testing.T) {
	for _, expOn := range []bool{false, true} {
		name := "exp_off"
		if expOn {
			name = "exp_on"
		}
		t.Run("message_endpoint_"+name, func(t *testing.T) {
			srv, _, _, target, disp := noWakeFixture(t, state.SuspendReasonIdle, expOn)

			rec := doRequest(t, srv, http.MethodPost,
				"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
				map[string]any{
					"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "conflict"),
					"wake":               true,
					"no_wake":            true,
				})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), ErrCodeInvalidRequest)
			assert.Empty(t, disp.getStartCalls())
		})

		t.Run("outbound_endpoint_"+name, func(t *testing.T) {
			srv, _, sender, target, disp := noWakeFixture(t, state.SuspendReasonIdle, expOn)

			rec := doAgentPostJSON(t, srv, sender,
				"/api/v1/projects/"+sender.ProjectID+"/agents/"+sender.ID+"/outbound-message",
				map[string]any{
					"recipient": "agent:" + target.Slug,
					"msg":       "conflict",
					"type":      "instruction",
					"wake":      true,
					"no_wake":   true,
				})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), ErrCodeInvalidRequest)
			assert.Empty(t, disp.getStartCalls())
		})
	}
}

func TestMessageNoWake_IdleSuspendedStoresWithoutWaking(t *testing.T) {
	t.Run("user message holds without waking", func(t *testing.T) {
		srv, s, _, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "FYI capacity notice"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Held, "message should be held awaiting resume")
		assert.NotEmpty(t, resp.MessageID)
		assert.Empty(t, disp.getStartCalls(), "no_wake must not resume an idle-suspended agent")
		assert.Empty(t, disp.getMessageCalls(), "no_wake must not dispatch to a suspended agent")

		gotAgent, err := s.GetAgent(context.Background(), target.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseSuspended), gotAgent.Phase)
		assert.Equal(t, string(state.SuspendReasonIdle), gotAgent.SuspendReason)

		msgRow, err := s.GetMessage(context.Background(), resp.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msgRow.DispatchState)
		assert.Equal(t, store.MessageHoldKindSuspended, msgRow.HoldKind)
	})

	t.Run("agent DM via message endpoint holds without waking", func(t *testing.T) {
		srv, s, sender, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)

		rec := doAgentPostJSON(t, srv, sender,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("agent:"+sender.Slug, "agent:"+target.Slug, "FYI from sibling"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var resp MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Held)
		assert.NotEmpty(t, resp.MessageID)
		assert.Empty(t, disp.getStartCalls())
		assert.Empty(t, disp.getMessageCalls())

		msgRow, err := s.GetMessage(context.Background(), resp.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msgRow.DispatchState)
		assert.Equal(t, store.MessageHoldKindSuspended, msgRow.HoldKind)
	})

	t.Run("agent DM via outbound-message endpoint holds without waking", func(t *testing.T) {
		srv, s, sender, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)

		rec := doAgentPostJSON(t, srv, sender,
			"/api/v1/projects/"+sender.ProjectID+"/agents/"+sender.ID+"/outbound-message",
			map[string]any{
				"conversation_ref": "@" + target.Slug,
				"msg":              "FYI outbound",
				"type":             "instruction",
				"no_wake":          true,
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, true, body["held"])
		msgID, _ := body["message_id"].(string)
		require.NotEmpty(t, msgID)
		assert.Empty(t, disp.getStartCalls())
		assert.Empty(t, disp.getMessageCalls())

		msgRow, err := s.GetMessage(context.Background(), msgID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageDispatchAwaitingSession, msgRow.DispatchState)
		assert.Equal(t, store.MessageHoldKindSuspended, msgRow.HoldKind)
	})
}

func TestMessageNoWake_DefaultBehaviourUnchanged(t *testing.T) {
	srv, s, _, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)
	noWakeReadyOnStart(t, s, target.ID)

	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
		map[string]any{
			"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "wake me normally"),
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, disp.getStartCalls(), 1, "default send without no_wake must still auto-wake idle-suspended agent")
	require.Len(t, disp.getMessageCalls(), 1)
}

func TestMessageNoWake_DeliveredOnNextNaturalWake(t *testing.T) {
	srv, s, _, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)

	// Step 1: Send FYI with no_wake: true -> held, not woken.
	rec := doRequest(t, srv, http.MethodPost,
		"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
		map[string]any{
			"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "deferred FYI notice"),
			"no_wake":            true,
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Held)
	require.Empty(t, disp.getStartCalls())
	require.Empty(t, disp.getMessageCalls())

	// Step 2: A subsequent normal message wakes the idle-suspended agent through
	// the real production auto-wake path, which rebinds and redrives the held
	// no_wake message once the agent becomes ready.
	noWakeReadyOnStart(t, s, target.ID)
	wakeRec := doRequest(t, srv, http.MethodPost,
		"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
		map[string]any{
			"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "natural wake trigger"),
		})
	require.Equal(t, http.StatusOK, wakeRec.Code, wakeRec.Body.String())
	require.Len(t, disp.getStartCalls(), 1, "subsequent normal message must wake the agent")

	require.Eventually(t, func() bool {
		row, err := s.GetMessage(context.Background(), resp.MessageID)
		return err == nil && row.DispatchState == store.MessageDispatchDispatched
	}, 5*time.Second, 25*time.Millisecond, "held no_wake message must be redriven once the agent wakes")

	msgs := disp.getMessageCalls()
	var sawDeferred bool
	for _, m := range msgs {
		if bytes.Contains([]byte(m.Message), []byte("deferred FYI notice")) {
			sawDeferred = true
		}
	}
	assert.True(t, sawDeferred, "dispatcher must receive the held deferred FYI notice after wake")
}

func TestMessageNoWake_OtherAgentStates(t *testing.T) {
	t.Run("running agent delivers immediately", func(t *testing.T) {
		srv, _, _, target, disp := noWakeFixture(t, "", true)

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "running target"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.Held)
		assert.Empty(t, disp.getStartCalls())
		require.Len(t, disp.getMessageCalls(), 1)
	})

	t.Run("user-suspended agent queues without waking", func(t *testing.T) {
		srv, s, _, target, disp := noWakeFixture(t, state.SuspendReasonUser, true)

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "user-suspended target"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp MessageDeliveryResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Held)
		assert.Empty(t, disp.getStartCalls())
		assert.Empty(t, disp.getMessageCalls())

		msgRow, err := s.GetMessage(context.Background(), resp.MessageID)
		require.NoError(t, err)
		assert.Equal(t, store.MessageHoldKindSuspended, msgRow.HoldKind)
	})

	t.Run("stopped agent returns 409 agent_not_running", func(t *testing.T) {
		srv, s, _, target, disp := noWakeFixture(t, "", true)
		require.NoError(t, s.UpdateAgentStatus(context.Background(), target.ID, store.AgentStatusUpdate{
			Phase: string(state.PhaseStopped),
		}))

		rec := doRequest(t, srv, http.MethodPost,
			"/api/v1/projects/"+target.ProjectID+"/agents/"+target.Slug+"/message",
			map[string]any{
				"structured_message": messages.NewInstruction("user:alice", "agent:"+target.Slug, "stopped target"),
				"no_wake":            true,
			})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeAgentNotRunning)
		assert.Empty(t, disp.getStartCalls())
	})
}

func TestMessageNoWake_MentionDoesNotAutoWakeIdleAgent(t *testing.T) {
	srv, s, sender, target, disp := noWakeFixture(t, state.SuspendReasonIdle, true)

	// Create a third running agent as the primary recipient, and @mention the idle-suspended target.
	primary := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "primary-nowake-mention",
		Name:            "primary-nowake-mention",
		ProjectID:       sender.ProjectID,
		Phase:           string(state.PhaseRunning),
		Activity:        "idle",
		RuntimeBrokerID: target.RuntimeBrokerID,
	}
	require.NoError(t, s.CreateAgent(context.Background(), primary))

	rec := doAgentPostJSON(t, srv, sender,
		"/api/v1/projects/"+primary.ProjectID+"/agents/"+primary.Slug+"/message",
		map[string]any{
			"structured_message": messages.NewInstruction("agent:"+sender.Slug, "agent:"+primary.Slug, "FYI @"+target.Slug),
			"mentions":           []string{target.Slug},
			"no_wake":            true,
		})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	srv.autoWakeWork.wg.Wait()

	var resp MessageDeliveryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.MentionResults, 1)
	assert.Equal(t, target.Slug, resp.MentionResults[0].Slug)
	assert.Equal(t, "held", resp.MentionResults[0].Status)
	assert.Empty(t, disp.getStartCalls(), "mention with no_wake must not auto-wake idle-suspended target")

	gotTarget, err := s.GetAgent(context.Background(), target.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), gotTarget.Phase)
}
