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

package desktopse2e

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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// fenceAdapter wraps the real local broker adapter. It records run-bound
// disconnects the Hub issues and offers two deterministic barriers: one
// inside a pending transfer (the pre-commit CheckLiveViewer of a target
// connection) and one inside a run fence (before the host disconnect of a
// run), so a lifecycle transition can be interleaved with them exactly.
type fenceAdapter struct {
	desktops.BrokerAdapter

	mu             sync.Mutex
	runDisconnects []string // principalID + "|" + runID
	liveChecks     map[string]int

	// blockLiveCheck, when set, blocks the n-th CheckLiveViewer for connID
	// until release is closed; entered is closed when the block is reached.
	blockLiveCheck struct {
		connID  string
		nth     int
		entered chan struct{}
		release chan struct{}
	}
	// blockFence, when set, blocks DisconnectPrincipalRun for principalID
	// and runID until release is closed; entered is closed when reached.
	blockFence struct {
		principalID, runID string
		entered, release   chan struct{}
		once               sync.Once
	}
}

func (a *fenceAdapter) CheckLiveViewer(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID string) error {
	a.liveCheckBarrier(connectionID)
	return a.BrokerAdapter.CheckLiveViewer(ctx, brokerID, desktopID, allocationID, connectionID, principalID)
}

func (a *fenceAdapter) CheckLiveViewerRun(ctx context.Context, brokerID, desktopID, allocationID, connectionID, principalID, runID string) error {
	a.liveCheckBarrier(connectionID)
	return a.BrokerAdapter.CheckLiveViewerRun(ctx, brokerID, desktopID, allocationID, connectionID, principalID, runID)
}

// liveCheckBarrier counts live checks per connection (either form) and
// blocks on the configured n-th one.
func (a *fenceAdapter) liveCheckBarrier(connectionID string) {
	a.mu.Lock()
	if a.liveChecks == nil {
		a.liveChecks = map[string]int{}
	}
	a.liveChecks[connectionID]++
	n := a.liveChecks[connectionID]
	b := a.blockLiveCheck
	a.mu.Unlock()
	if b.entered != nil && b.connID == connectionID && b.nth == n {
		close(b.entered)
		<-b.release
	}
}

func (a *fenceAdapter) DisconnectPrincipalRun(ctx context.Context, brokerID, desktopID, principalID, runID string) error {
	a.mu.Lock()
	a.runDisconnects = append(a.runDisconnects, principalID+"|"+runID)
	b := &a.blockFence
	a.mu.Unlock()
	if b.entered != nil && b.principalID == principalID && b.runID == runID {
		b.once.Do(func() {
			close(b.entered)
			<-b.release
		})
	}
	return a.BrokerAdapter.DisconnectPrincipalRun(ctx, brokerID, desktopID, principalID, runID)
}

func (a *fenceAdapter) disconnectsFor(principalID, runID string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, d := range a.runDisconnects {
		if d == principalID+"|"+runID {
			n++
		}
	}
	return n
}

// fenceHub is one real Hub with hub.desktops on, an opted-in project, a
// capturing flat desktop broker, one desktop created by the dev-token human
// (its owner), a second human enrolled as Viewer, and one running agent
// enrolled as Operator with a production-issued credential bound to its run.
type fenceHub struct {
	t        *testing.T
	st       store.Store
	srv      *hub.Server
	httpSrv  *httptest.Server
	cfg      hub.ServerConfig
	proj     *store.Project
	broker   *store.RuntimeBroker
	mgr      *desktop.BrokerDesktopManager
	src      *desktop.SyntheticCaptureSource
	adapter  *fenceAdapter
	desk     desktops.DesktopResponse
	observer *store.User
	obsJWT   string
	agent    *store.Agent
	agentTok string
	agentRun string
}

const (
	fenceRun1 = "run-fence-1"
	fenceRun2 = "run-fence-2"
)

func newFenceHub(t *testing.T, slug string) *fenceHub {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{"overrides": map[string]bool{experiments.Desktops: true}})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	proj := &store.Project{
		ID:     uuid.NewString(),
		Name:   "fence-" + slug,
		Slug:   "fence-" + slug,
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, proj))

	broker := &store.RuntimeBroker{
		ID:     uuid.NewString(),
		Name:   "flat-linux-fence",
		Slug:   "flat-linux-fence-" + slug,
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	src := desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42))
	local := desktops.NewLocalBrokerAdapter()
	mgr := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return src, nil
		},
	})
	local.RegisterBroker(broker.ID, mgr)
	adapter := &fenceAdapter{BrokerAdapter: local}

	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	h := &fenceHub{t: t, st: st, srv: srv, httpSrv: httpSrv, cfg: cfg, proj: proj, broker: broker, mgr: mgr, src: src, adapter: adapter}

	// The desktop, owned by the dev-token human.
	resp := h.do(cfg.DevAuthToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{Name: "Fence " + slug})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&h.desk))
	_ = resp.Body.Close()

	// A second human, project member and desktop Viewer.
	h.observer = &store.User{
		ID: uuid.NewString(), Email: "observer-" + slug + "@example.com", DisplayName: "Observer",
		Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(t, st.CreateUser(ctx, h.observer))
	memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: memberRD.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: h.observer.ID, ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
		DesktopID: h.desk.ID, PrincipalID: h.observer.ID, PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleViewer, GrantSource: "owner_grant",
	}))
	h.obsJWT, _, err = srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: h.observer.ID, Email: h.observer.Email, DisplayName: h.observer.DisplayName, Role: h.observer.Role, ClientType: hub.ClientTypeWeb,
	})
	require.NoError(t, err)

	// The agent: running, enrolled as Operator, credential bound to run 1.
	h.agent = &store.Agent{
		ID: uuid.NewString(), Slug: "fence-agent-" + slug, Name: "Fence Agent", ProjectID: proj.ID,
		Phase: string(state.PhaseRunning),
	}
	require.NoError(t, st.CreateAgent(ctx, h.agent))
	h.mintAgentRun(fenceRun1)
	resp = h.do(cfg.DevAuthToken, http.MethodPost, "/api/v1/desktops/"+h.desk.ID+"/participants", desktops.AddParticipantRequest{
		PrincipalID: h.agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	return h
}

// mintAgentRun issues a production agent credential for runID and records it
// with the run on the agent row, as a launch does.
func (h *fenceHub) mintAgentRun(runID string) {
	h.t.Helper()
	tok, cred, err := h.srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   h.agent.ID,
		ProjectID: h.proj.ID,
		AgentName: h.agent.Slug,
		Scopes:    []hub.AgentTokenScope{hub.AgentTokenScope("project:read"), hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(h.t, err)
	require.NotNil(h.t, cred)
	_, err = h.st.SetAgentRunID(context.Background(), h.agent.ID, runID, cred)
	require.NoError(h.t, err)
	h.agentTok, h.agentRun = tok, runID
}

func (h *fenceHub) do(token, method, path string, body any) *http.Response {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(h.t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, h.httpSrv.URL+path, &buf)
	require.NoError(h.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(h.t, err)
	return resp
}

func errCodeOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if code, ok := body["code"].(string); ok {
		return code
	}
	if inner, ok := body["error"].(map[string]any); ok {
		if code, ok := inner["code"].(string); ok {
			return code
		}
	}
	return ""
}

func (h *fenceHub) control(token, action string, req any) *http.Response {
	h.t.Helper()
	return h.do(token, http.MethodPost, "/api/v1/desktops/"+h.desk.ID+"/control/"+action, req)
}

func (h *fenceHub) gate() *desktop.InputGate {
	alloc, ok := h.mgr.GetByDesktopID(h.desk.ID)
	require.True(h.t, ok && alloc.Mux != nil)
	return alloc.Mux.Gate()
}

func (h *fenceHub) stored() *store.Desktop {
	h.t.Helper()
	d, err := h.st.GetDesktop(context.Background(), h.desk.ID)
	require.NoError(h.t, err)
	return d
}

func (h *fenceHub) agentRow() *store.Agent {
	h.t.Helper()
	a, err := h.st.GetAgent(context.Background(), h.agent.ID)
	require.NoError(h.t, err)
	return a
}

// dialStream opens the authenticated desktop stream with token, completes
// the RFB 3.8 handshake and returns the socket and its initial marker.
func (h *fenceHub) dialStream(token string) (*websocket.Conn, desktop.ObservationMarker) {
	h.t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(h.streamURL(), http.Header{
		"Authorization":                 []string{"Bearer " + token},
		desktop.ObservationMarkerHeader: []string{"1"},
	})
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = ws.Close() })
	_, ver, err := ws.ReadMessage()
	require.NoError(h.t, err)
	require.Equal(h.t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(h.t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage()
	require.NoError(h.t, err)
	require.NoError(h.t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(h.t, err)
	require.Equal(h.t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(h.t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(h.t, err)
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(h.t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(h.t, json.Unmarshal(data, &m))
		require.NotEmpty(h.t, m.ConnectionID)
		return ws, m
	}
}

func (h *fenceHub) streamURL() string {
	return "ws" + strings.TrimPrefix(h.httpSrv.URL, "http") + "/api/v1/desktops/" + h.desk.ID + "/stream"
}

// readCurrentMarker drains ws until the marker the gate currently requires
// for connID arrives.
func (h *fenceHub) readCurrentMarker(ws *websocket.Conn, connID string) desktop.ObservationMarker {
	h.t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(h.t, err)
		if mt != websocket.TextMessage {
			continue
		}
		var m desktop.ObservationMarker
		require.NoError(h.t, json.Unmarshal(data, &m))
		_, required, _, ctrlGen := h.gate().ViewerNeedsRenewal(connID)
		if m.ObservationSeq == required && m.ControlGeneration == ctrlGen {
			return m
		}
	}
}

// ack acknowledges the current observation of connID on ws for token.
func (h *fenceHub) ack(token string, ws *websocket.Conn, connID string) {
	h.t.Helper()
	m := h.readCurrentMarker(ws, connID)
	resp := h.control(token, "ack-observation", desktops.AckObservationRequest{
		ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
		SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
	})
	require.Equal(h.t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

// agentReady acknowledges and confirms the agent's target on ws.
func (h *fenceHub) agentReady(ws *websocket.Conn, connID string) {
	h.t.Helper()
	h.ack(h.agentTok, ws, connID)
	resp := h.control(h.agentTok, "confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"})
	require.Equal(h.t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
}

// ownerTakes connects the owner (dev token) and takes control.
func (h *fenceHub) ownerTakes() (*websocket.Conn, desktop.ObservationMarker) {
	h.t.Helper()
	ws, init := h.dialStream(h.cfg.DevAuthToken)
	resp := h.control(h.cfg.DevAuthToken, "take", desktops.ControlRequest{ConnectionID: init.ConnectionID})
	require.Equal(h.t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	return ws, init
}

func (h *fenceHub) passToAgent(agentConn string) *http.Response {
	h.t.Helper()
	return h.control(h.cfg.DevAuthToken, "pass", desktops.ControlRequest{TargetPrincipalID: h.agent.ID, ConnectionID: agentConn})
}

// handoffToAgent: owner takes, the agent connects, receives control,
// observes, confirms and types one accepted edit.
func (h *fenceHub) handoffToAgent() (ownerWS, agentWS *websocket.Conn, agentConn string, gen int64) {
	h.t.Helper()
	ownerWS, _ = h.ownerTakes()
	var init desktop.ObservationMarker
	agentWS, init = h.dialStream(h.agentTok)
	resp := h.passToAgent(init.ConnectionID)
	require.Equal(h.t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	h.agentReady(agentWS, init.ConnectionID)
	gen = h.stored().ControlGeneration
	h.acceptedEdit(agentWS, gen, 'a')
	return ownerWS, agentWS, init.ConnectionID, gen
}

// acceptedEdit sends one key-down on ws and waits until the gate admitted it
// at gen (the editor records it).
func (h *fenceHub) acceptedEdit(ws *websocket.Conn, gen int64, key uint32) {
	h.t.Helper()
	before := h.gate().MetricsSnapshot()[gen].Accepted
	require.NoError(h.t, ws.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, key)))
	require.Eventually(h.t, func() bool {
		return h.gate().MetricsSnapshot()[gen].Accepted == before+1
	}, 2*time.Second, 10*time.Millisecond)
}

func keyDownsOf(events []desktop.InputEvent) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == desktop.InputKindKey && ev.KeyDown {
			n++
		}
	}
	return n
}

func expectClosedStream(t *testing.T, ws *websocket.Conn, what string) {
	t.Helper()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := ws.ReadMessage()
		if err == nil {
			continue
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatalf("%s: expected the Hub to close the stream, got read timeout", what)
		}
		return
	}
}

func (h *fenceHub) expectOpenStream(ws *websocket.Conn, marker byte, what string) {
	h.t.Helper()
	h.src.PushFrame(desktop.MakeLiveTestFrame(32, 24, 1, marker))
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()
	for {
		mt, data, err := ws.ReadMessage()
		require.NoError(h.t, err, "%s: stream must remain open", what)
		if mt == websocket.BinaryMessage && len(data) > 16 && data[16] == marker {
			return
		}
	}
}

// expectStreamRefused asserts that token gets no served stream: either the
// upgrade is refused or the Hub closes the connection at its registration
// recheck, before any observation marker is delivered.
func (h *fenceHub) expectStreamRefused(token, what string) {
	h.t.Helper()
	ws, resp, err := websocket.DefaultDialer.Dial(h.streamURL(), http.Header{
		"Authorization": []string{"Bearer " + token}, desktop.ObservationMarkerHeader: []string{"1"},
	})
	if err != nil {
		require.NotNil(h.t, resp, what)
		assert.Contains(h.t, []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict}, resp.StatusCode, what)
		return
	}
	defer func() { _ = ws.Close() }()
	_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		mt, data, rerr := ws.ReadMessage()
		if rerr != nil {
			var netErr net.Error
			if errors.As(rerr, &netErr) && netErr.Timeout() {
				h.t.Fatalf("%s: expected the Hub to close the stream, got read timeout", what)
			}
			return
		}
		switch {
		case mt == websocket.TextMessage:
			h.t.Fatalf("%s: a refused stream must not deliver an observation marker", what)
		case mt == websocket.BinaryMessage && string(data) == desktop.RFBProtocolVersion38:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38))
		case mt == websocket.BinaryMessage && len(data) >= 2 && data[1] == desktop.RFBSecurityNone:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone})
		case mt == websocket.BinaryMessage && len(data) == 4:
			_ = ws.WriteMessage(websocket.BinaryMessage, []byte{1})
		}
	}
}

// lifecycle drives the production lifecycle route for the agent.
func (h *fenceHub) lifecycle(action string) *http.Response {
	h.t.Helper()
	return h.do(h.cfg.DevAuthToken, http.MethodPost, "/api/v1/agents/"+h.agent.ID+"/"+action, nil)
}

// resumeAs moves the agent row back to running under a fresh run with a
// fresh credential (what a resume launch records), without a broker.
func (h *fenceHub) resumeAs(runID string) {
	h.t.Helper()
	require.NoError(h.t, h.st.UpdateAgentStatus(context.Background(), h.agent.ID, store.AgentStatusUpdate{
		Phase: string(state.PhaseRunning), ContainerStatus: "running", StartWrite: true,
	}))
	h.mintAgentRun(runID)
	require.Equal(h.t, string(state.PhaseRunning), h.agentRow().Phase)
}

// assertFenced checks host and Hub paused with no operator, the grant and
// the allocation preserved.
func (h *fenceHub) assertFenced(allocationID string) {
	h.t.Helper()
	st := h.gate().Status()
	assert.True(h.t, st.ControlPaused, "host gate must be paused")
	assert.Empty(h.t, st.ActiveOperatorID)
	cur := h.stored()
	assert.True(h.t, cur.ControlPaused, "Hub row must be paused")
	assert.Empty(h.t, cur.ActiveOperatorID)
	assert.Empty(h.t, cur.PendingOperatorID)
	assert.Equal(h.t, st.ControlGeneration, cur.ControlGeneration)
	assert.Nil(h.t, cur.DeletedAt)
	assert.Equal(h.t, allocationID, cur.AllocationID, "allocation (drafts) retained")
	part, err := h.st.GetDesktopParticipant(context.Background(), h.desk.ID, h.agent.ID)
	require.NoError(h.t, err, "participant grant preserved")
	assert.Equal(h.t, store.DesktopRoleOperator, part.Role)
}

// runRetainedSocketScenario is the shared body for explicit suspend and
// stop: the agent drives with Shift held and its socket open; the lifecycle
// route fences it immediately; nothing more reaches the editor; the
// observer, grant and allocation survive; the old credential is dead after
// a suspend; after resume under a new run the stream reopens but control
// stays paused until a fresh explicit transfer, after which exactly one
// edit lands.
func runRetainedSocketScenario(t *testing.T, action string) {
	h := newFenceHub(t, action)
	alloc := h.stored().AllocationID
	ownerWS, agentWS, _, gen := h.handoffToAgent()
	defer func() { _ = ownerWS.Close() }()
	observerWS, _ := h.dialStream(h.obsJWT)

	h.acceptedEdit(agentWS, gen, desktop.KeysymShiftL)
	before := h.src.InjectedEvents()
	require.Equal(t, 2, keyDownsOf(before))

	resp := h.lifecycle(action)
	require.Equal(t, http.StatusOK, resp.StatusCode, "lifecycle %s", action)
	_ = resp.Body.Close()
	wantPhase := state.PhaseStopped
	if action == "suspend" {
		wantPhase = state.PhaseSuspended
	}
	require.Equal(t, string(wantPhase), h.agentRow().Phase)

	// Fenced synchronously with the lifecycle write: no wait, no polling.
	expectClosedStream(t, agentWS, "fenced agent stream")
	h.assertFenced(alloc)
	assert.Greater(t, h.stored().ControlGeneration, gen)
	assert.Equal(t, 1, h.adapter.disconnectsFor(h.agent.ID, fenceRun1), "the fence is bound to the stopped run")
	after := h.src.InjectedEvents()
	require.Len(t, after, len(before)+2, "held keys are released at the editor")
	releasedShift := false
	for _, ev := range after[len(before):] {
		assert.False(t, ev.KeyDown)
		releasedShift = releasedShift || ev.Keysym == desktop.KeysymShiftL
	}
	assert.True(t, releasedShift)
	h.expectOpenStream(observerWS, 0x51, "observer")

	// The retained client keeps writing on its socket: nothing lands.
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'z'))
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(false, 'z'))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, keyDownsOf(before), keyDownsOf(h.src.InjectedEvents()))

	// The old run's credential: refused after suspend (revoked with the
	// suspension); after a stop a reconnect is refused by the live-run check.
	oldTok := h.agentTok
	if action == "suspend" {
		r := h.do(oldTok, http.MethodGet, "/api/v1/desktops/"+h.desk.ID, nil)
		assert.Equal(t, http.StatusUnauthorized, r.StatusCode, "suspended run's token must be refused")
		_ = r.Body.Close()
	}
	h.expectStreamRefused(oldTok, "stale run credential")

	// Resume under run 2: the preserved grant admits the stream; control is
	// not restored; the agent's input is refused; target confirmation too.
	h.resumeAs(fenceRun2)
	agentWS2, init2 := h.dialStream(h.agentTok)
	assert.True(t, h.stored().ControlPaused, "resume must not restore control")
	curGen := h.stored().ControlGeneration
	require.NoError(t, agentWS2.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'q')))
	require.Eventually(t, func() bool {
		return h.gate().MetricsSnapshot()[curGen].RejectedByReason[desktop.RejectControlPaused] >= 1
	}, 2*time.Second, 10*time.Millisecond)
	confirm := h.control(h.agentTok, "confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Equal(t, http.StatusForbidden, confirm.StatusCode)
	_ = confirm.Body.Close()

	// Fresh explicit transfer to the new run: exactly one more edit lands.
	ownerWS2, _ := h.ownerTakes()
	defer func() { _ = ownerWS2.Close() }()
	resp = h.passToAgent(init2.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	h.agentReady(agentWS2, init2.ConnectionID)
	n := keyDownsOf(h.src.InjectedEvents())
	h.acceptedEdit(agentWS2, h.stored().ControlGeneration, 'b')
	assert.Equal(t, n+1, keyDownsOf(h.src.InjectedEvents()))
}

func TestE2E_AgentSuspendFence_ExplicitSuspendRetainedSocket(t *testing.T) {
	runRetainedSocketScenario(t, "suspend")
}

func TestE2E_AgentSuspendFence_StopRetainedSocket(t *testing.T) {
	runRetainedSocketScenario(t, "stop")
}

// TestE2E_AgentSuspendFence_UnrelatedHumanDriverPreserved: the owner drives
// and the agent only observes; suspending the agent closes the agent's
// stream and leaves the owner's control, generation and typing untouched.
func TestE2E_AgentSuspendFence_UnrelatedHumanDriverPreserved(t *testing.T) {
	h := newFenceHub(t, "human-driver")
	ownerWS, init := h.ownerTakes()
	defer func() { _ = ownerWS.Close() }()
	h.ack(h.cfg.DevAuthToken, ownerWS, init.ConnectionID)
	gen := h.stored().ControlGeneration
	h.acceptedEdit(ownerWS, gen, 'h')
	agentWS, _ := h.dialStream(h.agentTok)
	observerWS, _ := h.dialStream(h.obsJWT)

	resp := h.lifecycle("suspend")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	expectClosedStream(t, agentWS, "observing agent stream")
	cur := h.stored()
	assert.False(t, cur.ControlPaused, "the human driver is not paused")
	assert.Equal(t, gen, cur.ControlGeneration)
	st := h.gate().Status()
	assert.False(t, st.ControlPaused)
	assert.Equal(t, init.ConnectionID, st.DrivingConnID)
	h.acceptedEdit(ownerWS, gen, 'i')
	h.expectOpenStream(observerWS, 0x52, "observer")
	_, err := h.st.GetDesktopParticipant(context.Background(), h.desk.ID, h.agent.ID)
	require.NoError(t, err, "the agent's grant is preserved")
}

// TestE2E_AgentSuspendFence_SuspendBeforeConfirmTarget (ordering a): control
// was passed to the agent, which has not confirmed its target yet, when the
// suspension lands with its socket open. The transfer is fenced, the later
// confirm-target on the retained socket's credential is refused, control
// stays paused and no input ever reached the editor.
func TestE2E_AgentSuspendFence_SuspendBeforeConfirmTarget(t *testing.T) {
	h := newFenceHub(t, "pass-then-suspend")
	alloc := h.stored().AllocationID
	ownerWS, _ := h.ownerTakes()
	defer func() { _ = ownerWS.Close() }()
	agentWS, init := h.dialStream(h.agentTok)
	resp := h.passToAgent(init.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	m := h.readCurrentMarker(agentWS, init.ConnectionID)
	ackResp := h.control(h.agentTok, "ack-observation", desktops.AckObservationRequest{
		ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
		SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
	})
	require.Equal(t, http.StatusOK, ackResp.StatusCode)
	_ = ackResp.Body.Close()
	tok := h.agentTok

	resp = h.lifecycle("suspend")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	expectClosedStream(t, agentWS, "agent stream before target confirmation")
	h.assertFenced(alloc)
	confirm := h.control(tok, "confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"})
	assert.Contains(t, []int{http.StatusUnauthorized, http.StatusConflict}, confirm.StatusCode, "late target confirmation refused")
	_ = confirm.Body.Close()
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'x'))
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, h.src.InjectedEvents(), "no input before or after the suspension")
	assert.True(t, h.stored().ControlPaused)
}

// TestE2E_AgentSuspendFence_SuspendRacesPendingPass (ordering a, mid
// transfer): the Pass to the agent is held between host pause-ack and the
// conditional commit, after its eligibility recheck, while the suspension
// lands. The fence cancels the pending grant and closes the target
// connection, so the Pass is refused at its connection recheck, nothing
// activates and the owner can take control again.
func TestE2E_AgentSuspendFence_SuspendRacesPendingPass(t *testing.T) {
	h := newFenceHub(t, "mid-transfer")
	alloc := h.stored().AllocationID
	ownerWS, _ := h.ownerTakes()
	defer func() { _ = ownerWS.Close() }()
	agentWS, init := h.dialStream(h.agentTok)

	entered, release := make(chan struct{}), make(chan struct{})
	h.adapter.mu.Lock()
	h.adapter.blockLiveCheck.connID = init.ConnectionID
	h.adapter.blockLiveCheck.nth = 2 // the pre-commit recheck (the first is the handler's pre-check)
	h.adapter.blockLiveCheck.entered = entered
	h.adapter.blockLiveCheck.release = release
	h.adapter.mu.Unlock()

	passDone := make(chan *http.Response, 1)
	go func() { passDone <- h.passToAgent(init.ConnectionID) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("pass never reached the pre-commit recheck")
	}
	pending := h.stored()
	require.Equal(t, h.agent.ID, pending.PendingOperatorID, "transfer reserved and pending")

	resp := h.lifecycle("suspend")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	close(release)

	passResp := <-passDone
	assert.Equal(t, http.StatusConflict, passResp.StatusCode)
	assert.Equal(t, "target_connection_unavailable", errCodeOf(t, passResp))
	expectClosedStream(t, agentWS, "agent stream during pending transfer")
	h.assertFenced(alloc)
	assert.Greater(t, h.stored().ControlGeneration, pending.ControlGeneration, "pending grant superseded by a paused generation")
	assert.Empty(t, h.src.InjectedEvents())

	ownerWS2, _ := h.ownerTakes()
	_ = ownerWS2.Close()
}

// TestE2E_AgentSuspendFence_PassToSuspendedAgentRefused (ordering b): the
// agent is suspended first; a later Pass to it is refused fail closed and
// the owner keeps control.
func TestE2E_AgentSuspendFence_PassToSuspendedAgentRefused(t *testing.T) {
	h := newFenceHub(t, "pass-after-suspend")
	agentWS, init := h.dialStream(h.agentTok)
	resp := h.lifecycle("suspend")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	expectClosedStream(t, agentWS, "suspended agent stream")

	ownerWS, _ := h.ownerTakes()
	defer func() { _ = ownerWS.Close() }()
	gen := h.stored().ControlGeneration
	pass := h.passToAgent(init.ConnectionID)
	assert.Equal(t, http.StatusConflict, pass.StatusCode)
	assert.Equal(t, "agent_not_live", errCodeOf(t, pass))
	cur := h.stored()
	assert.False(t, cur.ControlPaused)
	assert.Empty(t, cur.PendingOperatorID)
	assert.Equal(t, gen, cur.ControlGeneration, "no reservation for a suspended target")
	_, err := h.st.GetDesktopParticipant(context.Background(), h.desk.ID, h.agent.ID)
	require.NoError(t, err)
}

// TestE2E_AgentSuspendFence_LateOldRunCleanupKeepsReplacement: the
// suspension's fence for run 1 is held at the host disconnect while the
// agent resumes under run 2, reconnects and receives a fresh explicit
// transfer. When the old run's cleanup proceeds it closes only run 1's
// socket and leaves run 2 driving.
func TestE2E_AgentSuspendFence_LateOldRunCleanupKeepsReplacement(t *testing.T) {
	h := newFenceHub(t, "late-cleanup")
	_, agentWS1, _, gen1 := h.handoffToAgent()

	entered, release := make(chan struct{}), make(chan struct{})
	h.adapter.mu.Lock()
	h.adapter.blockFence.principalID = h.agent.ID
	h.adapter.blockFence.runID = fenceRun1
	h.adapter.blockFence.entered = entered
	h.adapter.blockFence.release = release
	h.adapter.mu.Unlock()

	suspendDone := make(chan *http.Response, 1)
	go func() { suspendDone <- h.lifecycle("suspend") }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("suspend never reached the desktop fence")
	}
	require.Equal(t, string(state.PhaseSuspended), h.agentRow().Phase, "suspension recorded before the fence")

	// Replacement while the old run's cleanup is in flight: the owner
	// pauses run 1, takes, and passes to run 2, which confirms and types.
	h.resumeAs(fenceRun2)
	pause := h.control(h.cfg.DevAuthToken, "pause", desktops.ControlRequest{})
	require.Equal(t, http.StatusOK, pause.StatusCode)
	_ = pause.Body.Close()
	agentWS2, init2 := h.dialStream(h.agentTok)
	ownerWS2, _ := h.ownerTakes()
	defer func() { _ = ownerWS2.Close() }()
	resp := h.passToAgent(init2.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	h.agentReady(agentWS2, init2.ConnectionID)
	gen2 := h.stored().ControlGeneration
	require.Greater(t, gen2, gen1)
	h.acceptedEdit(agentWS2, gen2, 'r')

	close(release)
	susp := <-suspendDone
	require.Equal(t, http.StatusOK, susp.StatusCode)
	_ = susp.Body.Close()

	// Run 1's socket is closed by the late cleanup; run 2 keeps driving.
	expectClosedStream(t, agentWS1, "old run socket")
	cur := h.stored()
	assert.False(t, cur.ControlPaused, "replacement must keep control")
	assert.Equal(t, h.agent.ID, cur.ActiveOperatorID)
	assert.Equal(t, gen2, cur.ControlGeneration)
	st := h.gate().Status()
	assert.False(t, st.ControlPaused)
	assert.Equal(t, init2.ConnectionID, st.DrivingConnID)
	h.acceptedEdit(agentWS2, gen2, 's')
	assert.Equal(t, 1, h.adapter.disconnectsFor(h.agent.ID, fenceRun1))
}

// TestE2E_AgentSuspendFence_DeleteRevokesGrant: deleting the agent through
// the production route fences its control and stream and, unlike suspend
// or stop, removes its participant grant; the desktop itself survives.
func TestE2E_AgentSuspendFence_DeleteRevokesGrant(t *testing.T) {
	h := newFenceHub(t, "delete")
	alloc := h.stored().AllocationID
	ownerWS, agentWS, _, gen := h.handoffToAgent()
	defer func() { _ = ownerWS.Close() }()
	observerWS, _ := h.dialStream(h.obsJWT)

	resp := h.do(h.cfg.DevAuthToken, http.MethodDelete, "/api/v1/agents/"+h.agent.ID, nil)
	assert.Contains(t, []int{http.StatusNoContent, http.StatusAccepted}, resp.StatusCode)
	_ = resp.Body.Close()
	require.Eventually(t, func() bool {
		_, err := h.st.GetDesktopParticipant(context.Background(), h.desk.ID, h.agent.ID)
		return errors.Is(err, store.ErrNotFound)
	}, 10*time.Second, 20*time.Millisecond, "deletion must remove the agent's grant")

	expectClosedStream(t, agentWS, "deleted agent stream")
	st := h.gate().Status()
	assert.True(t, st.ControlPaused)
	cur := h.stored()
	assert.True(t, cur.ControlPaused)
	assert.Empty(t, cur.ActiveOperatorID)
	assert.Greater(t, cur.ControlGeneration, gen)
	assert.Nil(t, cur.DeletedAt, "the desktop survives the agent")
	assert.Equal(t, alloc, cur.AllocationID)
	h.expectOpenStream(observerWS, 0x53, "observer")
	_ = agentWS.WriteMessage(websocket.BinaryMessage, desktop.EncodeRFBKeyEvent(true, 'x'))
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, keyDownsOf(h.src.InjectedEvents()))
}

// mintCredential issues a production agent credential for runID without
// touching the agent row (the row keeps its current run).
func (h *fenceHub) mintCredential(runID string) string {
	h.t.Helper()
	tok, cred, err := h.srv.GetAgentTokenService().SignAgentToken(hub.AgentTokenGrant{
		AgentID:   h.agent.ID,
		ProjectID: h.proj.ID,
		AgentName: h.agent.Slug,
		Scopes:    []hub.AgentTokenScope{hub.AgentTokenScope("project:read"), hub.ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(h.t, err)
	require.NoError(h.t, h.st.CreateAgentCredential(context.Background(), cred))
	return tok
}

// TestE2E_AgentSuspendFence_RunIdentityRequired: through the real Hub, an
// agent credential that carries no run identity, or one of a superseded run
// while run-2 is current, gets no stream and no control (Take, Pass as
// caller, confirm-target), while the current run's credential streams and
// receives a fresh explicit transfer. Refusals are fail-closed whether the
// Hub's auth layer or the desktops area rejects them first.
func TestE2E_AgentSuspendFence_RunIdentityRequired(t *testing.T) {
	h := newFenceHub(t, "run-identity")
	ownerWS, _ := h.ownerTakes()
	defer func() { _ = ownerWS.Close() }()

	refusedAll := func(token, what string) {
		t.Helper()
		h.expectStreamRefused(token, what+" stream")
		for _, tc := range []struct {
			action string
			body   any
		}{
			{"take", desktops.ControlRequest{ConnectionID: "any"}},
			{"pass", desktops.ControlRequest{TargetPrincipalID: h.observer.ID, ConnectionID: "any"}},
			{"confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"}},
		} {
			resp := h.control(token, tc.action, tc.body)
			assert.Contains(t, []int{http.StatusUnauthorized, http.StatusConflict}, resp.StatusCode, "%s %s", what, tc.action)
			code := errCodeOf(t, resp)
			assert.NotEqual(t, "", code, "%s %s carries an error code", what, tc.action)
			t.Logf("%s %s: refused with %s", what, tc.action, code)
		}
	}

	// A credential without run identity, while the row is live in run-1.
	refusedAll(h.mintCredential(""), "run-less credential")
	assert.False(t, h.stored().ControlPaused, "the owner keeps driving")

	// Run-2 becomes current; the run-1 credential is superseded.
	run1Tok := h.agentTok
	h.mintAgentRun(fenceRun2)
	refusedAll(run1Tok, "superseded run-1 credential")
	cur := h.stored()
	assert.Empty(t, cur.PendingOperatorID)
	assert.False(t, cur.ControlPaused, "the owner keeps driving")

	// The current run's credential streams and receives a fresh transfer.
	agentWS, init := h.dialStream(h.agentTok)
	resp := h.passToAgent(init.ConnectionID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	h.agentReady(agentWS, init.ConnectionID)
	h.acceptedEdit(agentWS, h.stored().ControlGeneration, 'v')
	assert.Equal(t, init.ConnectionID, h.gate().Status().DrivingConnID)
}
