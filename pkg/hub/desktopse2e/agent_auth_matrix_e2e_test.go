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

package desktopse2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// Agent token transports accepted by the Hub's unified auth middleware.
const (
	transportBearer = "bearer"       // Authorization: Bearer <agent JWT>
	transportHeader = "agent-header" // X-Scion-Agent-Token: <agent JWT>
)

// Agent token scope names asserted as spec literals (never derived from the
// role tables under test).
const (
	scopeProjectRead       = "project:read"
	scopeAgentStatusUpdate = "agent:status:update"
	scopeAgentTokenRefresh = "agent:token:refresh"
	scopeAgentPortForward  = "agent:port:forward"
)

// shellRuntimeScopeNames is the maximum scope set a shell execution
// container token may carry (ptone/scion#9743), as a spec literal.
var shellRuntimeScopeNames = map[string]bool{
	scopeAgentStatusUpdate: true,
	scopeAgentTokenRefresh: true,
	scopeAgentPortForward:  true,
}

// agentAuthFixture is an isolated real Hub server (real UnifiedAuthMiddleware,
// real authorization service, real desktops handlers, real WebSocket stream)
// with no development token: a dev token would raise every agent role below
// full to full at mint (MintDevAuthOverride), hiding the per-role scope
// findings this matrix records. Humans authenticate with real session JWTs,
// agents with production-minted agent JWTs (AuthorizeAgentToken +
// SignAgentToken + recorded credential), never header-injected identities.
type agentAuthFixture struct {
	t       *testing.T
	ctx     context.Context
	st      store.Store
	srv     *hub.Server
	httpSrv *httptest.Server
	projA   *store.Project
	projB   *store.Project
	owner   *store.User
}

// agentPrincipal is a seeded agent together with its production-minted token.
// token is never logged or asserted on; only scope names and sanitized
// outcomes are recorded.
type agentPrincipal struct {
	label  string
	agent  *store.Agent
	token  string
	cred   *store.AgentCredential
	scopes []string
}

func newAgentAuthFixture(t *testing.T) *agentAuthFixture {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	ctx := context.Background()

	expPayload, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{experiments.Desktops: true},
	})
	require.NoError(t, err)
	_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
	require.NoError(t, err)

	projA := &store.Project{
		ID: uuid.NewString(), Name: "agent-auth-a", Slug: "agent-auth-a",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	projB := &store.Project{
		ID: uuid.NewString(), Name: "agent-auth-b", Slug: "agent-auth-b",
		Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
	}
	require.NoError(t, st.CreateProject(ctx, projA))
	require.NoError(t, st.CreateProject(ctx, projB))

	broker := &store.RuntimeBroker{
		ID: uuid.NewString(), Name: "flat-linux-agent-auth", Slug: "flat-linux-agent-auth",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
			EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		},
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projA.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	adapter := desktops.NewLocalBrokerAdapter()
	adapter.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID:           broker.ID,
		TargetID:           "linux:" + broker.ID,
		SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
		EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
		MaxDesktops:        2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	}))

	cfg := hub.DefaultServerConfig()
	cfg.Debug = true
	cfg.DesktopBrokerAdapter = adapter
	require.Empty(t, cfg.DevAuthToken, "the matrix runs without a development token")
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(httpSrv.Close)

	f := &agentAuthFixture{t: t, ctx: ctx, st: st, srv: srv, httpSrv: httpSrv, projA: projA, projB: projB}
	f.owner = f.seedUser("desk-owner", projA.ID, store.ProjectRoleOwner)
	return f
}

func (f *agentAuthFixture) seedUser(name, projectID, projectRole string) *store.User {
	f.t.Helper()
	u := &store.User{
		ID: uuid.NewString(), Email: name + "-" + uuid.NewString()[:8] + "@example.com",
		DisplayName: name, Role: store.UserRoleMember, Status: store.UserStatusActive,
	}
	require.NoError(f.t, f.st.CreateUser(f.ctx, u))
	rd, err := f.st.GetRoleDefinitionByName(f.ctx, projectRole, store.RoleScopeProject)
	require.NoError(f.t, err)
	_, err = f.st.CreateRoleBinding(f.ctx, &store.RoleBinding{
		ID: uuid.NewString(), RoleDefinitionID: rd.ID,
		PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: u.ID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID,
	})
	require.NoError(f.t, err)
	return u
}

func (f *agentAuthFixture) userToken(u *store.User) string {
	f.t.Helper()
	tok, _, err := f.srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
		UserID: u.ID, Email: u.Email, DisplayName: u.DisplayName, Role: u.Role, ClientType: hub.ClientTypeWeb,
	})
	require.NoError(f.t, err)
	return tok
}

// seedAgent stores an agent rooted at root (owner, ancestry and an active
// session-provenance delegation edge, the way an interactive create records
// it) in projectID with the given role and harness config.
func (f *agentAuthFixture) seedAgent(label, projectID string, root *store.User, role, harnessConfig string) *store.Agent {
	f.t.Helper()
	a := &store.Agent{
		ID: uuid.NewString(), Slug: label + "-" + uuid.NewString()[:8], Name: label,
		ProjectID: projectID, OwnerID: root.ID, CreatedBy: root.ID,
		Phase: "running", StateVersion: 1,
		Ancestry:      []string{root.ID},
		HarnessConfig: harnessConfig,
		AppliedConfig: &store.AgentAppliedConfig{AgentRole: role, HarnessConfig: harnessConfig},
		Created:       time.Now(), Updated: time.Now(),
	}
	require.NoError(f.t, f.st.CreateAgent(f.ctx, a))
	require.NoError(f.t, f.st.CreateDelegationEdge(f.ctx, &store.DelegationEdge{
		DelegatorType: store.DelegationPrincipalUser, DelegatorID: root.ID,
		DelegateType: store.DelegationPrincipalAgent, DelegateID: a.ID,
		ScopeType: store.RoleScopeProject, ScopeID: projectID,
		Role: role, Active: true,
		AuthorityProvenance: store.AuthorityProvenance{
			ProvenanceVersion: store.ProvenanceVersionV1, SourceCredentialKind: store.SourceCredentialSession,
			SourcePrincipalKind: store.DelegationPrincipalUser, SourcePrincipalID: root.ID,
		},
		EffectCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}))
	return a
}

// mint issues the agent's token the way a dispatcher mint site does:
// authorize (role scopes under the chain ceiling, shell cap, standing), sign
// for the agent's run, record the credential. It returns the principal with
// its sorted scope names; the token value is kept only for sending.
func (f *agentAuthFixture) mint(label string, a *store.Agent) *agentPrincipal {
	f.t.Helper()
	grant, err := f.srv.AuthorizeAgentToken(f.ctx, a)
	require.NoError(f.t, err, "%s: production mint must authorize", label)
	token, cred, err := f.srv.SignAgentToken(grant, a.RunID)
	require.NoError(f.t, err)
	require.NotNil(f.t, cred)
	require.NoError(f.t, f.st.CreateAgentCredential(f.ctx, cred))
	return &agentPrincipal{label: label, agent: a, token: token, cred: cred, scopes: scopeNames(grant.Scopes)}
}

func scopeNames(scopes []hub.AgentTokenScope) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		out = append(out, string(s))
	}
	sort.Strings(out)
	return out
}

// result is a sanitized HTTP outcome: status and the API error code, if any.
type result struct {
	status int
	code   string
	body   []byte
}

func (f *agentAuthFixture) do(method, path string, body any, setAuth func(*http.Request)) result {
	f.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	}
	req, err := http.NewRequest(method, f.httpSrv.URL+path, &buf)
	require.NoError(f.t, err)
	req.Header.Set("Content-Type", "application/json")
	setAuth(req)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(f.t, err)
	defer func() { _ = resp.Body.Close() }()
	var raw bytes.Buffer
	_, _ = raw.ReadFrom(resp.Body)
	res := result{status: resp.StatusCode, body: raw.Bytes()}
	var eb struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(res.body, &eb) == nil {
		res.code = eb.Error.Code
	}
	return res
}

func (f *agentAuthFixture) asUser(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func (f *agentAuthFixture) asAgent(p *agentPrincipal, transport string) func(*http.Request) {
	return func(r *http.Request) {
		switch transport {
		case transportBearer:
			r.Header.Set("Authorization", "Bearer "+p.token)
		case transportHeader:
			r.Header.Set("X-Scion-Agent-Token", p.token)
		default:
			f.t.Fatalf("unknown transport %q", transport)
		}
	}
}

func (f *agentAuthFixture) getDesktop(token, desktopID string) desktops.DesktopResponse {
	f.t.Helper()
	res := f.do(http.MethodGet, "/api/v1/desktops/"+desktopID, nil, f.asUser(token))
	require.Equal(f.t, http.StatusOK, res.status, string(res.body))
	var d desktops.DesktopResponse
	require.NoError(f.t, json.Unmarshal(res.body, &d))
	return d
}

// dialStream opens the desktop WebSocket stream with the given headers and,
// on upgrade, completes the RFB 3.8 handshake and reads the initial frame and
// observation marker. On refusal it returns the HTTP status.
func (f *agentAuthFixture) dialStream(desktopID string, hdr http.Header) (*websocket.Conn, desktop.ObservationMarker, int) {
	f.t.Helper()
	wsURL := "ws" + strings.TrimPrefix(f.httpSrv.URL, "http") + "/api/v1/desktops/" + desktopID + "/stream"
	hdr.Set(desktop.ObservationMarkerHeader, "1")
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		require.NotNil(f.t, resp, "dial error without HTTP response: %v", err)
		return nil, desktop.ObservationMarker{}, resp.StatusCode
	}
	f.t.Cleanup(func() { _ = ws.Close() })
	_, ver, err := ws.ReadMessage()
	require.NoError(f.t, err)
	require.Equal(f.t, desktop.RFBProtocolVersion38, string(ver))
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte(desktop.RFBProtocolVersion38)))
	_, _, err = ws.ReadMessage() // security types
	require.NoError(f.t, err)
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte{desktop.RFBSecurityNone}))
	_, secRes, err := ws.ReadMessage()
	require.NoError(f.t, err)
	require.Equal(f.t, uint32(0), binary.BigEndian.Uint32(secRes))
	require.NoError(f.t, ws.WriteMessage(websocket.BinaryMessage, []byte{1}))
	_, _, err = ws.ReadMessage() // ServerInit
	require.NoError(f.t, err)
	marker := readMarkerAtControlGeneration(f.t, ws, -1)
	return ws, marker, http.StatusSwitchingProtocols
}

func (f *agentAuthFixture) agentStreamHeader(p *agentPrincipal, transport string) http.Header {
	hdr := http.Header{}
	switch transport {
	case transportBearer:
		hdr.Set("Authorization", "Bearer "+p.token)
	case transportHeader:
		// Without an Authorization header the stream origin check requires a
		// same-origin Origin, as a browser would send.
		hdr.Set("X-Scion-Agent-Token", p.token)
		hdr.Set("Origin", f.httpSrv.URL)
	}
	return hdr
}

// readMarkerAtControlGeneration reads stream messages until an observation
// marker arrives whose control generation is want (any generation when want
// is negative), requiring at least one binary frame before it.
func readMarkerAtControlGeneration(t *testing.T, ws *websocket.Conn, want int64) desktop.ObservationMarker {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	sawBinary := false
	for time.Now().Before(deadline) {
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, data, err := ws.ReadMessage()
		_ = ws.SetReadDeadline(time.Time{})
		require.NoError(t, err)
		if mt == websocket.BinaryMessage {
			sawBinary = true
			continue
		}
		require.Equal(t, websocket.TextMessage, mt)
		var m desktop.ObservationMarker
		if json.Unmarshal(data, &m) != nil || m.Type != desktop.ObservationMarkerMessageType {
			continue
		}
		if want < 0 || m.ControlGeneration == want {
			require.True(t, sawBinary, "a binary frame must precede the observation marker")
			return m
		}
	}
	t.Fatalf("no observation marker at control generation %d", want)
	return desktop.ObservationMarker{}
}

func mapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func ackRequest(m desktop.ObservationMarker) desktops.AckObservationRequest {
	return desktops.AckObservationRequest{
		ConnectionID: m.ConnectionID, CorrelationToken: m.CorrelationToken, ObservationSeq: m.ObservationSeq,
		SessionGeneration: m.SessionGeneration, ControlGeneration: m.ControlGeneration, Width: m.Width, Height: m.Height,
	}
}

// controlSnapshot is the control state a refused agent take must leave
// untouched.
type controlSnapshot struct {
	generation                int64
	paused                    bool
	activeOperator, pendingOp string
}

func (f *agentAuthFixture) snapshot(desktopID string) controlSnapshot {
	f.t.Helper()
	d, err := f.st.GetDesktop(f.ctx, desktopID)
	require.NoError(f.t, err)
	return controlSnapshot{generation: d.ControlGeneration, paused: d.ControlPaused, activeOperator: d.ActiveOperatorID, pendingOp: d.PendingOperatorID}
}

// assertAgentTakeRefused sends an agent take over the given transport and
// asserts the 403 agent_self_take_forbidden refusal with no reservation or
// generation change.
func (f *agentAuthFixture) assertAgentTakeRefused(label string, p *agentPrincipal, transport, desktopID, connectionID string) {
	f.t.Helper()
	before := f.snapshot(desktopID)
	res := f.do(http.MethodPost, "/api/v1/desktops/"+desktopID+"/control/take", desktops.ControlRequest{ConnectionID: connectionID}, f.asAgent(p, transport))
	assert.Equal(f.t, http.StatusForbidden, res.status, "%s: agent take must be refused (%s)", label, string(res.body))
	assert.Equal(f.t, "agent_self_take_forbidden", res.code, "%s: refusal code", label)
	assert.Equal(f.t, before, f.snapshot(desktopID), "%s: refused agent take must not change control state", label)
	f.t.Logf("matrix: take %s via %s -> %d %s", label, transport, res.status, res.code)
}

// TestComponent_RealHubServer_AgentJWTAuthMatrix_PassOnlyControl exercises
// the production authentication and authorization stack with production-
// minted agent JWTs over both token transports (ptone/scion#13013): the
// mint and refresh scope caps per role, the desktop HTTP and WebSocket route
// matrix for a stock shell, a project-read agent without a desktop grant, an
// enrolled Viewer, an enrolled Operator and a cross-project agent, and the
// pilot control boundary: an agent never takes control on its own (free or
// occupied desktop), it receives it only by the human driver's explicit pass
// and its own target confirmation. Token values are never logged.
func TestComponent_RealHubServer_AgentJWTAuthMatrix_PassOnlyControl(t *testing.T) {
	f := newAgentAuthFixture(t)
	ownerTok := f.userToken(f.owner)
	observer := f.seedUser("desk-observer", f.projA.ID, store.ProjectRoleMember)
	observerTok := f.userToken(observer)

	// Agents: roles readonly, baseline and full in project A, a shell
	// execution container in project A, and a baseline agent in project B.
	operator := f.mint("operator-baseline", f.seedAgent("operator", f.projA.ID, f.owner, string(hub.AgentRoleBaseline), ""))
	viewer := f.mint("viewer-full", f.seedAgent("viewer", f.projA.ID, f.owner, string(hub.AgentRoleFull), ""))
	readonly := f.mint("nonparticipant-readonly", f.seedAgent("readonly", f.projA.ID, f.owner, string(hub.AgentRoleReadOnly), ""))
	shell := f.mint("shell-baseline", f.seedAgent("shell", f.projA.ID, f.owner, string(hub.AgentRoleBaseline), config.ShellHarnessConfigName))
	crossOwner := f.seedUser("desk-owner-b", f.projB.ID, store.ProjectRoleOwner)
	cross := f.mint("cross-project-baseline", f.seedAgent("cross", f.projB.ID, crossOwner, string(hub.AgentRoleBaseline), ""))
	all := []*agentPrincipal{operator, viewer, readonly, shell, cross}

	// --- 1. Mint shell caps and project read vs project update -----------
	t.Run("mint scopes", func(t *testing.T) {
		for _, p := range all {
			t.Logf("mint: %s role=%q scopes=%v", p.label, p.agent.AppliedConfig.AgentRole, p.scopes)
		}
		for _, p := range []*agentPrincipal{operator, viewer, readonly, cross} {
			assert.Contains(t, p.scopes, scopeProjectRead, "%s: a non-shell role carries project:read", p.label)
		}
		assert.NotContains(t, shell.scopes, scopeProjectRead, "shell: capped token carries no project:read")
		for _, s := range shell.scopes {
			assert.True(t, shellRuntimeScopeNames[s], "shell: scope %q outside the shell runtime cap", s)
		}
		assert.Contains(t, shell.scopes, scopeAgentTokenRefresh, "shell: keeps token refresh")
		assert.Contains(t, operator.scopes, scopeAgentTokenRefresh, "baseline: carries token refresh")
		assert.NotContains(t, readonly.scopes, scopeAgentTokenRefresh, "readonly: carries no token refresh")
		for _, p := range all {
			for _, s := range p.scopes {
				assert.False(t, s == "project:update" || s == "project:write", "%s: scope %q would map to project mutation", p.label, s)
			}
		}
		// No agent token scope maps to project.update in the permission
		// registry, so no agent JWT can satisfy the desktop mutation routes.
		for _, perm := range permissions.Registry {
			if perm.ID == "project.update" {
				assert.Empty(t, perm.AgentScopes, "project.update must have no agent token scope")
			}
		}
	})

	// --- Desktops: D1 with human owner + observer, agent Operator and agent
	// Viewer; D2 with the human owner only. ---------------------------------
	createD1 := f.do(http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/desktops", desktops.CreateDesktopRequest{Name: "D1"}, f.asUser(ownerTok))
	require.Equal(t, http.StatusCreated, createD1.status, string(createD1.body))
	var d1 desktops.DesktopResponse
	require.NoError(t, json.Unmarshal(createD1.body, &d1))
	createD2 := f.do(http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/desktops", desktops.CreateDesktopRequest{Name: "D2"}, f.asUser(ownerTok))
	require.Equal(t, http.StatusCreated, createD2.status, string(createD2.body))
	var d2 desktops.DesktopResponse
	require.NoError(t, json.Unmarshal(createD2.body, &d2))

	for _, p := range []desktops.AddParticipantRequest{
		{PrincipalID: observer.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleViewer},
		{PrincipalID: operator.agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator},
		{PrincipalID: viewer.agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleViewer},
	} {
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/participants", p, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
	}

	// --- 2a. Management routes: denied for every agent JWT ----------------
	t.Run("management denied", func(t *testing.T) {
		for _, p := range all {
			for _, transport := range []string{transportBearer, transportHeader} {
				res := f.do(http.MethodPost, "/api/v1/projects/"+f.projA.ID+"/desktops", desktops.CreateDesktopRequest{Name: "by-agent"}, f.asAgent(p, transport))
				assert.Equal(t, http.StatusForbidden, res.status, "%s/%s create: %s", p.label, transport, string(res.body))
				res = f.do(http.MethodDelete, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(p, transport))
				assert.Equal(t, http.StatusForbidden, res.status, "%s/%s delete: %s", p.label, transport, string(res.body))
				res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/participants", desktops.AddParticipantRequest{
					PrincipalID: readonly.agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
				}, f.asAgent(p, transport))
				assert.Equal(t, http.StatusForbidden, res.status, "%s/%s participant add: %s", p.label, transport, string(res.body))
				res = f.do(http.MethodDelete, "/api/v1/desktops/"+d1.ID+"/participants/"+observer.ID, nil, f.asAgent(p, transport))
				assert.Equal(t, http.StatusForbidden, res.status, "%s/%s participant remove: %s", p.label, transport, string(res.body))
			}
		}
		// Nothing changed: D1 still has its four participants and is live.
		cur := f.getDesktop(ownerTok, d1.ID)
		assert.Len(t, cur.Participants, 4)
		res := f.do(http.MethodGet, "/api/v1/projects/"+f.projA.ID+"/desktops", nil, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status)
		var listed struct {
			Desktops []desktops.DesktopResponse `json:"desktops"`
		}
		require.NoError(t, json.Unmarshal(res.body, &listed))
		assert.Len(t, listed.Desktops, 2)
	})

	// --- 2b. Read routes: project read AND a current typed agent grant ------
	// listFor returns the desktop IDs the agent's list call shows.
	listFor := func(t *testing.T, p *agentPrincipal, transport string) (int, []string) {
		t.Helper()
		res := f.do(http.MethodGet, "/api/v1/projects/"+f.projA.ID+"/desktops", nil, f.asAgent(p, transport))
		if res.status != http.StatusOK {
			return res.status, nil
		}
		var listed struct {
			Desktops []desktops.DesktopResponse `json:"desktops"`
		}
		require.NoError(t, json.Unmarshal(res.body, &listed))
		ids := make([]string, 0, len(listed.Desktops))
		for _, d := range listed.Desktops {
			ids = append(ids, d.ID)
		}
		return res.status, ids
	}
	// missingBody is the answer for a desktop that does not exist; an agent
	// without a grant must receive exactly the same bytes.
	missingBody := f.do(http.MethodGet, "/api/v1/desktops/"+uuid.NewString(), nil, f.asAgent(operator, transportBearer))
	require.Equal(t, http.StatusNotFound, missingBody.status)
	assertHidden := func(t *testing.T, label string, p *agentPrincipal, transport, desktopID string) {
		t.Helper()
		res := f.do(http.MethodGet, "/api/v1/desktops/"+desktopID, nil, f.asAgent(p, transport))
		assert.Equal(t, http.StatusNotFound, res.status, "%s: %s", label, string(res.body))
		assert.Equal(t, string(missingBody.body), string(res.body), "%s: inaccessible must be indistinguishable from missing", label)
	}
	t.Run("read routes", func(t *testing.T) {
		for _, transport := range []string{transportBearer, transportHeader} {
			// (a) Two desktops, grant on D1 only: list is exactly [D1]; D2 is 404.
			for _, p := range []*agentPrincipal{operator, viewer} {
				status, ids := listFor(t, p, transport)
				assert.Equal(t, http.StatusOK, status, "%s/%s list", p.label, transport)
				assert.Equal(t, []string{d1.ID}, ids, "%s/%s list shows only the granted desktop", p.label, transport)
				res := f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(p, transport))
				assert.Equal(t, http.StatusOK, res.status, "%s/%s get D1: %s", p.label, transport, string(res.body))
				assertHidden(t, p.label+"/"+transport+" get non-enrolled D2", p, transport, d2.ID)
			}
			// Project read without any desktop grant: empty list, 404 on both.
			status, ids := listFor(t, readonly, transport)
			assert.Equal(t, http.StatusOK, status, "readonly/%s list is authorized", transport)
			assert.Empty(t, ids, "readonly/%s list shows no desktop", transport)
			assertHidden(t, "readonly/"+transport+" get D1", readonly, transport, d1.ID)
			assertHidden(t, "readonly/"+transport+" get D2", readonly, transport, d2.ID)
			// (c) Wrong project and (e) stock shell: the project check fails first (403).
			for _, c := range []struct {
				p   *agentPrincipal
				why string
			}{{shell, "shell token has no project:read"}, {cross, "cross-project agent"}} {
				status, _ := listFor(t, c.p, transport)
				assert.Equal(t, http.StatusForbidden, status, "%s/%s list (%s)", c.p.label, transport, c.why)
				res := f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(c.p, transport))
				assert.Equal(t, http.StatusForbidden, res.status, "%s/%s get D1 (%s): %s", c.p.label, transport, c.why, string(res.body))
			}
		}
		// Human reads are unchanged: the owner and the enrolled observer see
		// both desktops, and the observer (a project member enrolled on D1
		// only) still reads D2 on project read alone.
		res := f.do(http.MethodGet, "/api/v1/projects/"+f.projA.ID+"/desktops", nil, f.asUser(observerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		var humanList struct {
			Desktops []desktops.DesktopResponse `json:"desktops"`
		}
		require.NoError(t, json.Unmarshal(res.body, &humanList))
		assert.Len(t, humanList.Desktops, 2)
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d2.ID, nil, f.asUser(observerTok))
		assert.Equal(t, http.StatusOK, res.status, string(res.body))
	})

	// (b) Lost access, then regranted.
	t.Run("grant removed and regranted", func(t *testing.T) {
		res := f.do(http.MethodDelete, "/api/v1/desktops/"+d1.ID+"/participants/"+operator.agent.ID, nil, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		status, ids := listFor(t, operator, transportBearer)
		assert.Equal(t, http.StatusOK, status)
		assert.Empty(t, ids, "list after the grant is removed")
		assertHidden(t, "operator get D1 after the grant is removed", operator, transportHeader, d1.ID)
		_, _, wsStatus := f.dialStream(d1.ID, f.agentStreamHeader(operator, transportBearer))
		assert.Equal(t, http.StatusForbidden, wsStatus, "stream after the grant is removed")

		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/participants", desktops.AddParticipantRequest{
			PrincipalID: operator.agent.ID, PrincipalKind: store.DesktopPrincipalAgent, Role: store.DesktopRoleOperator,
		}, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		status, ids = listFor(t, operator, transportHeader)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, []string{d1.ID}, ids, "list after the grant is restored")
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(operator, transportBearer))
		assert.Equal(t, http.StatusOK, res.status, "get D1 after the grant is restored: %s", string(res.body))
	})

	// (d) Principal-ID aliasing: a participant row recorded under the agent's
	// ID but for the human principal kind is not the agent's grant.
	t.Run("principal kind mismatch is no grant", func(t *testing.T) {
		require.NoError(t, f.st.UpsertDesktopParticipant(f.ctx, &store.DesktopParticipant{
			DesktopID: d2.ID, PrincipalID: readonly.agent.ID, PrincipalKind: store.DesktopPrincipalHuman, Role: store.DesktopRoleOwner,
		}))
		t.Cleanup(func() { _ = f.st.DeleteDesktopParticipant(f.ctx, d2.ID, readonly.agent.ID) })
		for _, transport := range []string{transportBearer, transportHeader} {
			status, ids := listFor(t, readonly, transport)
			assert.Equal(t, http.StatusOK, status)
			assert.Empty(t, ids, "aliased row must not list D2 (%s)", transport)
			assertHidden(t, "aliased row get D2 ("+transport+")", readonly, transport, d2.ID)
			_, _, wsStatus := f.dialStream(d2.ID, f.agentStreamHeader(readonly, transport))
			assert.Equal(t, http.StatusForbidden, wsStatus, "aliased row must not open the stream (%s)", transport)
		}
	})

	// --- 2c. Stream: participants only, both transports ---------------------
	var operatorWS *websocket.Conn
	var operatorMarker desktop.ObservationMarker
	t.Run("stream", func(t *testing.T) {
		var status int
		operatorWS, operatorMarker, status = f.dialStream(d1.ID, f.agentStreamHeader(operator, transportBearer))
		require.Equal(t, http.StatusSwitchingProtocols, status, "operator agent stream over bearer")
		require.NotEmpty(t, operatorMarker.ConnectionID)

		viewerWS, viewerMarker, status := f.dialStream(d1.ID, f.agentStreamHeader(viewer, transportHeader))
		require.Equal(t, http.StatusSwitchingProtocols, status, "viewer agent stream over X-Scion-Agent-Token")
		require.NotNil(t, viewerWS)
		// A viewer acknowledges observation without gaining control.
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/ack-observation", ackRequest(viewerMarker), f.asAgent(viewer, transportHeader))
		assert.Equal(t, http.StatusOK, res.status, string(res.body))
		var ack map[string]any
		require.NoError(t, json.Unmarshal(res.body, &ack))
		assert.Equal(t, false, ack["is_driving_connection"])

		for _, c := range []struct {
			p         *agentPrincipal
			transport string
			desktopID string
			why       string
		}{
			{readonly, transportBearer, d1.ID, "project read without a desktop grant"},
			{readonly, transportHeader, d1.ID, "project read without a desktop grant"},
			{shell, transportBearer, d1.ID, "shell token"},
			{cross, transportBearer, d1.ID, "cross-project agent"},
			{cross, transportHeader, d1.ID, "cross-project agent"},
			{operator, transportBearer, d2.ID, "operator not enrolled on D2"},
		} {
			_, _, status := f.dialStream(c.desktopID, f.agentStreamHeader(c.p, c.transport))
			assert.Equal(t, http.StatusForbidden, status, "%s/%s stream (%s)", c.p.label, c.transport, c.why)
		}
		// (f) The stream refusal of an ungranted agent is a bare error: no
		// participant roster, operator, broker or allocation detail leaks
		// through it (there is no other desktop event or notification route).
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID+"/stream", nil, f.asAgent(readonly, transportBearer))
		assert.Equal(t, http.StatusForbidden, res.status)
		var bare map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(res.body, &bare))
		assert.Equal(t, []string{"error"}, mapKeys(bare), "stream refusal body")
		for _, leak := range []string{d1.BrokerID, d1.AllocationID, f.owner.ID, operator.agent.ID, `"participants"`, `"active_operator_id"`, `"control_state"`} {
			assert.NotContains(t, string(res.body), leak)
		}
	})
	require.NotNil(t, operatorWS)

	// --- 3. Control: agent self-take refused on a FREE desktop --------------
	t.Run("agent take refused on free desktop", func(t *testing.T) {
		d := f.getDesktop(ownerTok, d1.ID)
		require.True(t, d.ControlPaused)
		require.Empty(t, d.ActiveOperatorID)
		f.assertAgentTakeRefused("operator agent (live stream) on free D1", operator, transportBearer, d1.ID, operatorMarker.ConnectionID)
		f.assertAgentTakeRefused("operator agent (live stream) on free D1", operator, transportHeader, d1.ID, operatorMarker.ConnectionID)
		f.assertAgentTakeRefused("viewer agent on free D1", viewer, transportBearer, d1.ID, "any")
		f.assertAgentTakeRefused("project-read agent without grant on free D1", readonly, transportBearer, d1.ID, "any")
		f.assertAgentTakeRefused("operator agent on non-enrolled free D2", operator, transportBearer, d2.ID, operatorMarker.ConnectionID)
		// Pass by an agent that drives nothing is refused too.
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pass", desktops.ControlRequest{
			TargetPrincipalID: operator.agent.ID, ConnectionID: operatorMarker.ConnectionID,
		}, f.asAgent(operator, transportBearer))
		assert.Equal(t, http.StatusForbidden, res.status, string(res.body))
	})

	// Human owner takes D1 on its own session stream.
	ownerWS, ownerMarker, status := f.dialStream(d1.ID, http.Header{"Authorization": []string{"Bearer " + ownerTok}})
	require.Equal(t, http.StatusSwitchingProtocols, status)
	require.NotNil(t, ownerWS)
	takeRes := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/take", desktops.ControlRequest{ConnectionID: ownerMarker.ConnectionID}, f.asUser(ownerTok))
	require.Equal(t, http.StatusOK, takeRes.status, string(takeRes.body))

	// --- 4. Control: agent self-take refused on an OCCUPIED desktop ---------
	t.Run("agent take refused on occupied desktop", func(t *testing.T) {
		d := f.getDesktop(ownerTok, d1.ID)
		require.Equal(t, f.owner.ID, d.ActiveOperatorID)
		require.False(t, d.ControlPaused)
		f.assertAgentTakeRefused("operator agent (live stream) on occupied D1", operator, transportBearer, d1.ID, operatorMarker.ConnectionID)
		f.assertAgentTakeRefused("operator agent (live stream) on occupied D1", operator, transportHeader, d1.ID, operatorMarker.ConnectionID)
		f.assertAgentTakeRefused("viewer agent on occupied D1", viewer, transportHeader, d1.ID, "any")
		// Non-driver agent pass while a human drives: refused.
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pass", desktops.ControlRequest{
			TargetPrincipalID: operator.agent.ID, ConnectionID: operatorMarker.ConnectionID,
		}, f.asAgent(operator, transportBearer))
		assert.Equal(t, http.StatusForbidden, res.status, string(res.body))
		assert.Equal(t, "not_authorized_to_pass", res.code)
		// The human driver is unaffected.
		assert.Equal(t, f.owner.ID, f.getDesktop(ownerTok, d1.ID).ActiveOperatorID)
	})

	// --- 5. Explicit transfer: human pass -> agent confirm-target succeeds --
	t.Run("explicit human pass to agent operator", func(t *testing.T) {
		passRes := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pass", desktops.ControlRequest{
			TargetPrincipalID: operator.agent.ID, ConnectionID: operatorMarker.ConnectionID,
		}, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, passRes.status, string(passRes.body))
		var passed desktops.DesktopResponse
		require.NoError(t, json.Unmarshal(passRes.body, &passed))
		require.Equal(t, operator.agent.ID, passed.ActiveOperatorID)
		require.Equal(t, store.DesktopPrincipalAgent, passed.ActiveOperatorKind)
		require.False(t, passed.ControlPaused)

		// Target confirmation before a fresh observation of the driven
		// generation is refused; after the correlated ack it succeeds.
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"}, f.asAgent(operator, transportBearer))
		assert.Equal(t, http.StatusConflict, res.status, string(res.body))

		m := readMarkerAtControlGeneration(t, operatorWS, passed.ControlGeneration)
		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/ack-observation", ackRequest(m), f.asAgent(operator, transportBearer))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		var ack map[string]any
		require.NoError(t, json.Unmarshal(res.body, &ack))
		assert.Equal(t, true, ack["is_driving_connection"])

		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/confirm-target", desktops.ConfirmTargetRequest{TargetID: "editor-main"}, f.asAgent(operator, transportHeader))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		var confirmed map[string]any
		require.NoError(t, json.Unmarshal(res.body, &confirmed))
		assert.Equal(t, true, confirmed["confirmed"])

		// Even while driving, the agent's own take stays refused and changes
		// nothing (it still drives afterwards).
		f.assertAgentTakeRefused("driving agent on D1", operator, transportBearer, d1.ID, operatorMarker.ConnectionID)
		assert.Equal(t, operator.agent.ID, f.getDesktop(ownerTok, d1.ID).ActiveOperatorID)

		// The driving agent releases control (pause is the release route).
		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pause", nil, f.asAgent(operator, transportBearer))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		released := f.getDesktop(ownerTok, d1.ID)
		assert.True(t, released.ControlPaused)
		assert.Empty(t, released.ActiveOperatorID)

		// Released is free again: the agent still cannot take it back.
		f.assertAgentTakeRefused("released agent on free D1", operator, transportBearer, d1.ID, operatorMarker.ConnectionID)
	})

	// --- 6. Human take / release unaffected; pass to an agent viewer refused -
	t.Run("human control unaffected", func(t *testing.T) {
		res := f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/take", desktops.ControlRequest{ConnectionID: ownerMarker.ConnectionID}, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pass", desktops.ControlRequest{
			TargetPrincipalID: viewer.agent.ID, ConnectionID: "any",
		}, f.asUser(ownerTok))
		assert.Equal(t, http.StatusForbidden, res.status, string(res.body))
		assert.Equal(t, "viewer_cannot_operate", res.code)
		// The observing human (viewer) cannot take either.
		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/take", desktops.ControlRequest{ConnectionID: "any"}, f.asUser(observerTok))
		assert.Equal(t, http.StatusForbidden, res.status, string(res.body))
		assert.Equal(t, "viewer_cannot_operate", res.code)
		res = f.do(http.MethodPost, "/api/v1/desktops/"+d1.ID+"/control/pause", nil, f.asUser(ownerTok))
		require.Equal(t, http.StatusOK, res.status, string(res.body))
		assert.True(t, f.getDesktop(ownerTok, d1.ID).ControlPaused)
	})

	// --- 7. Revoked agent credential: stream and reads refused -------------
	t.Run("revoked viewer agent", func(t *testing.T) {
		require.NoError(t, f.st.RevokeAgentCredential(f.ctx, viewer.cred.ID, "test", "revoked"))
		_, _, status := f.dialStream(d1.ID, f.agentStreamHeader(viewer, transportBearer))
		assert.Equal(t, http.StatusUnauthorized, status, "revoked agent JWT must not open the stream")
		_, _, status = f.dialStream(d1.ID, f.agentStreamHeader(viewer, transportHeader))
		assert.Equal(t, http.StatusUnauthorized, status, "revoked agent JWT must not open the stream (header transport)")
		res := f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(viewer, transportBearer))
		assert.Equal(t, http.StatusUnauthorized, res.status, string(res.body))
		// The enrolled operator with a live credential is unaffected.
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(operator, transportBearer))
		assert.Equal(t, http.StatusOK, res.status, string(res.body))
	})

	// --- 8. Refresh shell caps: refreshed scopes equal minted scopes --------
	t.Run("refresh scopes", func(t *testing.T) {
		refresh := func(p *agentPrincipal) (result, []string) {
			t.Helper()
			res := f.do(http.MethodPost, "/api/v1/agents/"+p.agent.ID+"/token/refresh", nil, f.asAgent(p, transportBearer))
			if res.status != http.StatusOK {
				return res, nil
			}
			var body struct {
				Token string `json:"token"`
			}
			require.NoError(t, json.Unmarshal(res.body, &body))
			require.NotEmpty(t, body.Token)
			claims, err := f.srv.GetAgentTokenService().ValidateAgentToken(body.Token)
			require.NoError(t, err)
			require.Equal(t, p.agent.ID, claims.Subject)
			p.token = body.Token // the old credential is revoked by the refresh
			return res, scopeNames(claims.Scopes)
		}

		res, refreshedShell := refresh(shell)
		require.Equal(t, http.StatusOK, res.status, "shell refresh: %s", string(res.body))
		assert.Equal(t, shell.scopes, refreshedShell, "shell: refreshed scopes equal minted scopes")
		for _, s := range refreshedShell {
			assert.True(t, shellRuntimeScopeNames[s], "shell refresh: scope %q outside the shell runtime cap", s)
		}
		t.Logf("refresh: %s scopes=%v", shell.label, refreshedShell)

		oldOperatorToken := operator.token
		res, refreshedOperator := refresh(operator)
		require.Equal(t, http.StatusOK, res.status, "operator refresh: %s", string(res.body))
		assert.Equal(t, operator.scopes, refreshedOperator, "baseline: refreshed scopes equal minted scopes")
		assert.Contains(t, refreshedOperator, scopeProjectRead)
		t.Logf("refresh: %s scopes=%v", operator.label, refreshedOperator)
		// The presented (old) token is revoked by the refresh; the refreshed
		// one reaches the desktop routes with the same outcomes.
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+oldOperatorToken) })
		assert.Equal(t, http.StatusUnauthorized, res.status, "pre-refresh operator token: %s", string(res.body))
		res = f.do(http.MethodGet, "/api/v1/desktops/"+d1.ID, nil, f.asAgent(operator, transportHeader))
		assert.Equal(t, http.StatusOK, res.status, "refreshed operator token read: %s", string(res.body))
		f.assertAgentTakeRefused("refreshed operator agent on free D1", operator, transportBearer, d1.ID, operatorMarker.ConnectionID)

		res, _ = refresh(readonly)
		assert.Equal(t, http.StatusForbidden, res.status, "readonly carries no agent:token:refresh: %s", string(res.body))
		t.Logf("refresh: %s -> %d (no refresh scope)", readonly.label, res.status)
	})

	// Sanitized summary for the evidence log: labels, roles and scope names
	// only.
	var summary []string
	for _, p := range all {
		summary = append(summary, fmt.Sprintf("%s=%v", p.label, p.scopes))
	}
	t.Logf("matrix complete: %s", strings.Join(summary, "; "))
}
