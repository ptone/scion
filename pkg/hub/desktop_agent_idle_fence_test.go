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
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// enableIdleSweepAndDesktopsForTest turns on the idle-suspend sweep and the
// hub.desktops experiment on srv.
func enableIdleSweepAndDesktopsForTest(t *testing.T, srv *Server, after time.Duration) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.IdleSuspend || e.Name == experiments.Desktops {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.IdleSuspend))
	require.True(t, srv.experimentEnabled(experiments.Desktops))
	srv.mu.Lock()
	srv.config.AutoSuspendIdle = true
	srv.config.IdleSuspendAfter = after
	srv.mu.Unlock()
}

// idleFenceDialStream opens the authenticated desktop stream for token,
// completes the RFB 3.8 handshake and returns the socket with its initial
// observation marker.
func idleFenceDialStream(t *testing.T, httpURL, desktopID, token string) (*websocket.Conn, desktop.ObservationMarker) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(httpURL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Authorization":                 []string{"Bearer " + token},
		desktop.ObservationMarkerHeader: []string{"1"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ws.Close() })
	_, ver, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(t, err)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m))
		return ws, m
	}
}

// idleFenceCurrentMarker drains ws until the marker gate requires for connID.
func idleFenceCurrentMarker(t *testing.T, gate *desktop.InputGate, ws *websocket.Conn, connID string) desktop.ObservationMarker {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(t, json.Unmarshal(data, &m))
		_, required, _, ctrlGen := gate.ViewerNeedsRenewal(connID)
		if m.ObservationSeq == required && m.ControlGeneration == ctrlGen {
			return m
		}
	}
}

// TestIdleSuspend_FencesDesktopControlOfSuspendedRun runs the production
// idle auto-suspend (autoSuspendAgents, as the scheduler's worker does) for
// an agent that is driving a desktop with its socket open and a key held.
// Recording the idle suspension fences the run at once: the socket is
// closed, the host and the Hub row are paused, the held key is released at
// the editor, the agent's grant and the allocation remain, and nothing the
// retained client sends afterwards reaches the editor.
func TestIdleSuspend_FencesDesktopControlOfSuspendedRun(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	disp := &runIntentDispatcher{}
	srv.SetDispatcher(disp)
	enableIdleSweepAndDesktopsForTest(t, srv, 15*time.Minute)

	now := time.Now().UTC()
	pastGrace := now.Add(-20 * time.Minute)
	agent := newIdleCandidateBrokerAgent(t, s, "desktop-fence", string(state.ActivityIdle), &pastGrace, now.Add(-30*time.Second))
	require.NotEmpty(t, agent.RunID)

	// Opt the agent's project into desktops and give it a capturing flat
	// desktop broker; wire the adapter into the server.
	proj, err := s.GetProject(ctx, agent.ProjectID)
	require.NoError(t, err)
	if proj.Labels == nil {
		proj.Labels = map[string]string{}
	}
	proj.Labels[desktops.ProjectExperimentOptInLabel] = "true"
	require.NoError(t, s.UpdateProject(ctx, proj))
	deskBroker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-idle-fence",
		Slug:   "flat-linux-idle-fence",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, deskBroker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: deskBroker.ID, BrokerName: deskBroker.Name, Status: store.BrokerStatusOnline,
	}))
	src := desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42))
	adapter := desktops.NewLocalBrokerAdapter()
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           deskBroker.ID,
		TargetID:           "linux:" + deskBroker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        1,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return src, nil
		},
	})
	adapter.RegisterBroker(deskBroker.ID, mgr)
	srv.desktopBrokerAdapter = adapter

	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)
	do := func(token, method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// The desktop (owned by the dev-token human) with the agent as Operator.
	resp := do(testDevToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{Name: "Idle Fence"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var desk desktops.DesktopResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&desk))
	_ = resp.Body.Close()
	resp = do(testDevToken, http.MethodPost, "/api/v1/desktops/"+desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	alloc, ok := mgr.GetByDesktopID(desk.ID)
	require.True(t, ok)
	gate := alloc.Mux.Gate()

	// A production credential bound to the agent's current run.
	agentTok, cred, err := srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID: agent.ID, ProjectID: proj.ID, AgentName: agent.Slug,
		Scopes: []AgentTokenScope{AgentTokenScope("project:read"), ScopeAgentStatusUpdate},
	}, agent.RunID)
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))

	// Owner takes and passes to the agent, which observes, confirms and
	// types with Shift held.
	ownerWS, ownerInit := idleFenceDialStream(t, httpSrv.URL, desk.ID, testDevToken)
	defer func() { _ = ownerWS.Close() }()
	resp = do(testDevToken, http.MethodPost, "/api/v1/desktops/"+desk.ID+"/control/take", desktops.ControlRequest{ConnectionID: ownerInit.ConnectionID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	agentWS, agentInit := idleFenceDialStream(t, httpSrv.URL, desk.ID, agentTok)
	resp = do(testDevToken, http.MethodPost, "/api/v1/desktops/"+desk.ID+"/control/pass", desktops.ControlRequest{TargetPrincipalID: agent.ID, ConnectionID: agentInit.ConnectionID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	m := idleFenceCurrentMarker(t, gate, agentWS, agentInit.ConnectionID)
	resp = do(agentTok, http.MethodPost, "/api/v1/desktops/"+desk.ID+"/control/ack-observation", desktops.AckObservationRequest{
		ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
		SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	resp = do(agentTok, http.MethodPost, "/api/v1/desktops/"+desk.ID+"/control/confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	stored, err := s.GetDesktop(ctx, desk.ID)
	require.NoError(t, err)
	gen := stored.ControlGeneration
	require.NoError(t, agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, desktop.KeysymShiftL)))
	require.Eventually(t, func() bool { return gate.MetricsSnapshot()[gen].Accepted == 1 }, 2*time.Second, 10*time.Millisecond)
	before := src.InjectedEvents()
	require.Len(t, before, 1)

	// The production idle auto-suspend, as the worker runs it.
	srv.autoSuspendAgents(ctx, []autoSuspendItem{{agent: *agent, reason: state.SuspendReasonIdle}})
	got, err := s.GetAgent(ctx, agent.ID)
	require.NoError(t, err)
	require.Equal(t, string(state.PhaseSuspended), got.Phase)
	require.Equal(t, string(state.SuspendReasonIdle), got.SuspendReason)
	assert.EqualValues(t, 1, disp.stops.Load())

	// Fenced with the suspension: socket closed, host and Hub paused, Shift
	// released, grant and allocation kept.
	_ = agentWS.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, rerr := agentWS.ReadMessage()
		if rerr == nil {
			continue
		}
		var netErr net.Error
		if errors.As(rerr, &netErr) && netErr.Timeout() {
			t.Fatal("idle suspension must close the agent's stream")
		}
		break
	}
	st := gate.Status()
	assert.True(t, st.ControlPaused)
	assert.Empty(t, st.ActiveOperatorID)
	after, err := s.GetDesktop(ctx, desk.ID)
	require.NoError(t, err)
	assert.True(t, after.ControlPaused)
	assert.Empty(t, after.ActiveOperatorID)
	assert.Empty(t, after.PendingOperatorID)
	assert.Greater(t, after.ControlGeneration, gen)
	assert.Equal(t, st.ControlGeneration, after.ControlGeneration)
	assert.Equal(t, stored.AllocationID, after.AllocationID)
	assert.Nil(t, after.DeletedAt)
	events := src.InjectedEvents()
	require.Len(t, events, 2, "the held Shift is released at the editor")
	assert.Equal(t, desktop.KeysymShiftL, events[1].Keysym)
	assert.False(t, events[1].KeyDown)
	part, err := s.GetDesktopParticipant(ctx, desk.ID, agent.ID)
	require.NoError(t, err, "idle suspension keeps the agent's grant")
	assert.Equal(t, store.DesktopRoleOperator, part.Role)

	// The retained client's later input never reaches the editor, and the
	// suspended run's credential is refused.
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, src.InjectedEvents(), 2)
	r := do(agentTok, http.MethodGet, "/api/v1/desktops/"+desk.ID, nil)
	assert.Equal(t, http.StatusUnauthorized, r.StatusCode)
	_ = r.Body.Close()
}
