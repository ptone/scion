// Copyright 2027 Google LLC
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

// The project Desktops setting end to end through the Hub handler on the
// single-connection SQLite store (ptone/scion#13436). PostgreSQL lock
// contention is not exercised here.

package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type desktopSettingsFixture struct {
	srv     *Server
	st      store.Store
	project *store.Project
	users   map[string]*store.User
}

// browserRequest performs a request as a cookie-session browser would after
// the web server has bridged the cookie to the user's session token.
func browserRequest(t *testing.T, srv *Server, user *store.User, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	// A bounded deadline turns a single-connection deadlock into a failure.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body))).WithContext(authctx.WithCookieBridged(ctx))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+req.Host)
	if user != nil {
		token, _, _, err := srv.userTokenService.GenerateTokenPair(user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func newDesktopSettingsFixture(t *testing.T) *desktopSettingsFixture {
	t.Helper()
	srv, st := testServer(t)
	enableHubExperiments(t, srv, st, map[string]bool{experiments.Desktops: true})
	ctx := context.Background()
	f := &desktopSettingsFixture{srv: srv, st: st, users: map[string]*store.User{}}
	f.project = &store.Project{ID: tid("ds-project"), Name: "ds", Slug: "ds", Labels: map[string]string{"team": "a"}}
	require.NoError(t, st.CreateProject(ctx, f.project))
	for _, name := range []string{"owner", "admin", "editor", "updater", "member", "outsider", "expired", "hubadmin", "suspended"} {
		f.users[name] = createTestUser(t, st, "ds-"+name, name+"@ds.test")
	}
	grantProjectRole(t, st, f.users["owner"].ID, f.project.ID, store.ProjectRoleOwner)
	grantProjectRole(t, st, f.users["suspended"].ID, f.project.ID, store.ProjectRoleOwner)
	grantProjectRole(t, st, f.users["admin"].ID, f.project.ID, store.ProjectRoleAdmin)
	grantProjectRole(t, st, f.users["member"].ID, f.project.ID, store.ProjectRoleViewer)
	f.grantCustom(t, "editor", "ds-editor", []string{"project.read", "project.update"}, nil)
	f.grantCustom(t, "updater", "ds-updater", []string{"project.update", "project.clone"}, nil)

	owner, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	past := time.Now().Add(-time.Hour)
	f.bind(t, "expired", owner.ID, &past)

	super, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: super.ID, PrincipalType: store.RoleBindingPrincipalUser,
		PrincipalID: f.users["hubadmin"].ID, ScopeType: store.RoleScopeSystem, CreatedBy: store.SystemReconcileCreatedBy,
	})
	require.NoError(t, err)

	suspended := *f.users["suspended"]
	suspended.Status = "suspended"
	require.NoError(t, st.UpdateUser(ctx, &suspended))
	return f
}

func (f *desktopSettingsFixture) bind(t *testing.T, user, roleID string, expires *time.Time) {
	t.Helper()
	_, err := f.st.CreateRoleBinding(context.Background(), &store.RoleBinding{
		RoleDefinitionID: roleID, PrincipalType: store.RoleBindingPrincipalUser, PrincipalID: f.users[user].ID,
		ScopeType: store.RoleScopeProject, ScopeID: f.project.ID, ExpiresAt: expires, CreatedBy: "test",
	})
	require.NoError(t, err)
}

func (f *desktopSettingsFixture) grantCustom(t *testing.T, user, name string, perms []string, expires *time.Time) {
	t.Helper()
	rd := &store.RoleDefinition{ID: tid(name), Name: name, ScopeType: store.RoleScopeProject, Permissions: perms}
	_, err := f.st.CreateRoleDefinition(context.Background(), rd)
	require.NoError(t, err)
	f.bind(t, user, rd.ID, expires)
}

func (f *desktopSettingsFixture) path(suffix string) string {
	return "/api/v1/projects/" + f.project.ID + suffix
}

func (f *desktopSettingsFixture) optedIn(t *testing.T) bool {
	t.Helper()
	p, err := f.st.GetProject(context.Background(), f.project.ID)
	require.NoError(t, err)
	return store.ProjectDesktopsOptedIn(p.Labels)
}

func (f *desktopSettingsFixture) setOptIn(t *testing.T, enabled bool) {
	t.Helper()
	require.NoError(t, f.st.SetProjectDesktopsOptIn(context.Background(), f.project.ID, f.optedIn(t), enabled))
}

func (f *desktopSettingsFixture) put(t *testing.T, user, body string) *httptest.ResponseRecorder {
	t.Helper()
	return browserRequest(t, f.srv, f.users[user], http.MethodPut, f.path("/desktop-settings"), body, nil)
}

func (f *desktopSettingsFixture) get(t *testing.T, user string) *httptest.ResponseRecorder {
	t.Helper()
	return browserRequest(t, f.srv, f.users[user], http.MethodGet, f.path("/desktop-settings"), "", nil)
}

const (
	enableBody  = `{"enabled":true,"expectedEnabled":false}`
	disableBody = `{"enabled":false,"expectedEnabled":true}`
)

func TestDesktopSettings_ActorMatrix(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	cases := []struct {
		user   string
		status int
	}{
		{"", http.StatusUnauthorized},
		{"outsider", http.StatusNotFound},
		{"updater", http.StatusNotFound},
		{"expired", http.StatusNotFound},
		{"member", http.StatusForbidden},
		{"editor", http.StatusForbidden},
		{"admin", http.StatusForbidden},
		{"hubadmin", http.StatusForbidden},
		{"suspended", http.StatusForbidden},
		{"owner", http.StatusOK},
	}
	// Refusals do not depend on the stored setting.
	for _, optedIn := range []bool{false, true} {
		f.setOptIn(t, optedIn)
		for _, tc := range cases {
			rec := f.get(t, tc.user)
			if tc.user == "suspended" {
				// Refused by request authentication or in the transaction.
				assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code, "%s GET", tc.user)
			} else {
				assert.Equal(t, tc.status, rec.Code, "%s GET opted=%v: %s", tc.user, optedIn, rec.Body)
			}
			if tc.user != "owner" {
				body := enableBody
				if optedIn {
					body = disableBody
				}
				rec = f.put(t, tc.user, body)
				assert.NotEqual(t, http.StatusOK, rec.Code, "%s PUT", tc.user)
				assert.Equal(t, optedIn, f.optedIn(t), "%s PUT must not change the setting", tc.user)
			}
			// The advisory capability follows the same rule.
			detail := browserRequest(t, f.srv, f.users[tc.user], http.MethodGet, f.path(""), "", nil)
			if detail.Code == http.StatusOK {
				var got ProjectWithCapabilities
				require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &got))
				assert.Equal(t, tc.user == "owner", got.CanConfigureDesktops, "%s capability", tc.user)
			}
		}
	}
}

func TestDesktopSettings_SaveStaleAndStrictBody(t *testing.T) {
	f := newDesktopSettingsFixture(t)

	rec := f.put(t, "owner", enableBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"enabled":true}`, rec.Body.String())
	p, err := f.st.GetProject(context.Background(), f.project.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "a", store.ProjectLabelDesktops: "true"}, p.Labels)

	rec = f.put(t, "owner", enableBody)
	require.Equal(t, http.StatusConflict, rec.Code, "stale expectedEnabled")
	assert.JSONEq(t, `{"enabled":true}`, f.get(t, "owner").Body.String())

	for _, body := range []string{
		``, `{}`, `{"enabled":false}`, `{"expectedEnabled":true}`,
		`{"enabled":"false","expectedEnabled":true}`, `{"enabled":0,"expectedEnabled":true}`,
		`{"enabled":null,"expectedEnabled":true}`,
		`{"enabled":false,"expectedEnabled":true,"extra":1}`,
		`{"enabled":false,"expectedEnabled":true}{}`,
	} {
		assert.Equal(t, http.StatusBadRequest, f.put(t, "owner", body).Code, "body %q", body)
	}
	assert.True(t, f.optedIn(t))

	require.Equal(t, http.StatusOK, f.put(t, "owner", disableBody).Code)
	p, err = f.st.GetProject(context.Background(), f.project.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "a"}, p.Labels)
}

// Only a direct browser session is admitted, and it is refused before any
// transaction begins.
func TestDesktopSettings_NonBrowserCredentialsAndCSRF(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	var transactions int
	installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		return &hubstorefakes.HookStore{Store: inner, OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
			transactions++
			return inner.WithTx(ctx, fn)
		}}
	})

	// A bearer session token that did not arrive on a browser cookie.
	rec := doRequestAsUser(t, f.srv, f.users["owner"], http.MethodGet, f.path("/desktop-settings"), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rec = doRequestAsUser(t, f.srv, f.users["owner"], http.MethodPut, f.path("/desktop-settings"), map[string]bool{"enabled": true, "expectedEnabled": false})
	assert.Equal(t, http.StatusForbidden, rec.Code)

	for name, headers := range map[string]map[string]string{
		"foreign origin": {"Origin": "https://evil.example"},
		"no origin":      {"Origin": ""},
		"cross site":     {"Sec-Fetch-Site": "cross-site"},
	} {
		rec = browserRequest(t, f.srv, f.users["owner"], http.MethodPut, f.path("/desktop-settings"), enableBody, headers)
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
	}
	assert.Zero(t, transactions)
	assert.False(t, f.optedIn(t))
}

func TestDesktopSettings_ExperimentOffAndMissingProject(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	rec := browserRequest(t, f.srv, f.users["owner"], http.MethodGet, "/api/v1/projects/"+tid("ds-missing")+"/desktop-settings", "", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	hidden := f.get(t, "outsider")
	assert.Equal(t, rec.Body.String(), hidden.Body.String(), "hidden and missing projects answer alike")

	enableHubExperiments(t, f.srv, f.st, map[string]bool{experiments.Desktops: false})
	assert.Equal(t, http.StatusNotFound, f.get(t, "owner").Code)
	assert.Equal(t, http.StatusNotFound, f.put(t, "owner", enableBody).Code)
	assert.Equal(t, http.StatusUnauthorized, f.get(t, "").Code)
	detail := browserRequest(t, f.srv, f.users["owner"], http.MethodGet, f.path(""), "", nil)
	assert.NotContains(t, detail.Body.String(), "canConfigureDesktops")
}

// Ownership moves take effect on the next decision.
func TestDesktopSettings_OwnershipTransfer(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	ctx := context.Background()
	require.Equal(t, http.StatusOK, f.get(t, "owner").Code)

	owner, err := f.st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	bindings, err := f.st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.users["owner"].ID)
	require.NoError(t, err)
	for _, b := range bindings {
		if b.ScopeID == f.project.ID {
			require.NoError(t, f.st.DeleteRoleBinding(ctx, b.ID))
		}
	}
	// The new owner's admin role is replaced, not stacked.
	bindings, err = f.st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.users["admin"].ID)
	require.NoError(t, err)
	for _, b := range bindings {
		if b.ScopeID == f.project.ID {
			require.NoError(t, f.st.DeleteRoleBinding(ctx, b.ID))
		}
	}
	f.bind(t, "admin", owner.ID, nil)

	assert.NotEqual(t, http.StatusOK, f.put(t, "owner", enableBody).Code)
	assert.Equal(t, http.StatusOK, f.put(t, "admin", enableBody).Code)
}

// A store fault is not a denial and never changes the setting.
func TestDesktopSettings_StoreFaultsFailClosed(t *testing.T) {
	boom := errors.New("boom")
	for name, arm := range map[string]func(h *hubstorefakes.HookStore){
		"user lock": func(h *hubstorefakes.HookStore) {
			h.OnLockUserRowForShare = func(context.Context, string) error { return boom }
		},
		"project lock": func(h *hubstorefakes.HookStore) {
			h.OnLockProjectForMembership = func(context.Context, string) error { return boom }
		},
		"write": func(h *hubstorefakes.HookStore) {
			h.OnSetProjectDesktopsOptIn = func(context.Context, string, bool, bool) error { return boom }
		},
		"bindings": func(h *hubstorefakes.HookStore) {
			h.OnListRoleBindingsForPrincipal = func(context.Context, string, string) ([]*store.RoleBinding, error) { return nil, boom }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDesktopSettingsFixture(t)
			installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
				return &hubstorefakes.HookStore{Store: inner, OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
					return inner.WithTx(ctx, func(tx store.Store) error {
						h := &hubstorefakes.HookStore{Store: tx}
						arm(h)
						return fn(h)
					})
				}}
			})
			rec := f.put(t, "owner", enableBody)
			assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "boom")
			assert.False(t, f.optedIn(t))
		})
	}
}

func TestDesktopOptInLabel_GenericWritersAndDisclosure(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	patch := func(user, body string) *httptest.ResponseRecorder {
		return browserRequest(t, f.srv, f.users[user], http.MethodPatch, f.path(""), body, nil)
	}
	key := store.ProjectLabelDesktops
	set := func(v string) string { return `{"labels":{"` + key + `":` + v + `}}` }

	for _, optedIn := range []bool{false, true} {
		f.setOptIn(t, optedIn)
		// Deltas are refused, even from the owner.
		for _, v := range []string{`null`, `"false"`} {
			assert.Equal(t, http.StatusBadRequest, patch("owner", set(v)).Code, "opted=%v value %s", optedIn, v)
		}
		// A reader's exact echo is ignored; without read every value is
		// refused the same way.
		want := http.StatusBadRequest
		if optedIn {
			want = http.StatusOK
		}
		assert.Equal(t, want, patch("owner", set(`"true"`)).Code)
		blind := patch("updater", set(`"true"`))
		assert.Equal(t, http.StatusBadRequest, blind.Code)
		assert.Equal(t, blind.Body.String(), patch("updater", set(`"other"`)).Body.String())
		assert.Equal(t, optedIn, f.optedIn(t))

		// Unrelated edits keep working and keep the stored key.
		rec := patch("updater", `{"labels":{"team":"b"}}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), key, "no disclosure without read")
		assert.Equal(t, optedIn, f.optedIn(t))
		rec = patch("owner", `{"name":"ds2"}`)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, optedIn, bytes.Contains(rec.Body.Bytes(), []byte(key)), "readers keep seeing it")
	}

	// Idempotent create and template toggle by an update-only caller.
	f.setOptIn(t, true)
	rec := browserRequest(t, f.srv, f.users["updater"], http.MethodPost, f.path("/set-template"), `{"isTemplate":false}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), key)

	// New projects cannot opt in by label.
	for _, path := range []string{"/api/v1/projects", "/api/v1/projects/register"} {
		rec = doRequest(t, f.srv, http.MethodPost, path, map[string]any{"name": "fresh", "labels": map[string]string{key: "true"}})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", path, rec.Body)
		assert.Contains(t, rec.Body.String(), key)
	}
	_, err := f.st.GetProjectBySlug(context.Background(), "fresh")
	assert.ErrorIs(t, err, store.ErrNotFound, "refused before any write")

	// An existing project ignores supplied labels.
	f.setOptIn(t, false)
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/projects", map[string]any{"id": f.project.ID, "name": "ds", "labels": map[string]string{key: "true"}})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, f.optedIn(t))
}

func TestDesktopOptInLabel_NotPortable(t *testing.T) {
	got := filterPortableProjectLabels(map[string]string{store.ProjectLabelDesktops: "true", "team": "a"}, true)
	assert.Equal(t, map[string]string{"team": "a"}, got)
	got = filterPortableProjectLabels(map[string]string{store.ProjectLabelDesktops: "true", "team": "a"}, false)
	assert.Equal(t, map[string]string{"team": "a"}, got)
}

// A delegated agent identity is not a browser user, whatever else the request
// carries.
func TestDesktopSettings_DelegatedIdentityIsNotACaller(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	ctx := contextWithIdentity(context.Background(), &DelegatedAgentIdentity{})
	userID, authenticated := desktopSettingsDeps{s: f.srv}.Caller(authctx.WithCookieBridged(ctx))
	assert.Empty(t, userID, "no user to act as (authenticated=%v)", authenticated)
}

// Authority is decided inside the write transaction, so a binding removed after
// the request authenticated is honoured.
func TestDesktopSettings_RevokedBeforeTheWriteDecides(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) store.Store {
		return &hubstorefakes.HookStore{Store: inner, OnWithTx: func(ctx context.Context, fn func(store.Store) error) error {
			bindings, err := inner.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.users["owner"].ID)
			if err != nil {
				return err
			}
			for _, b := range bindings {
				if b.ScopeID == f.project.ID {
					if err := inner.DeleteRoleBinding(ctx, b.ID); err != nil {
						return err
					}
				}
			}
			return inner.WithTx(ctx, fn)
		}}
	})
	assert.Equal(t, http.StatusNotFound, f.put(t, "owner", enableBody).Code)
	assert.False(t, f.optedIn(t))
}

func TestDesktopSettings_ConflictingSavesHaveOneWinner(t *testing.T) {
	f := newDesktopSettingsFixture(t)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = f.put(t, "owner", enableBody).Code })
	}
	wg.Wait()
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, codes)
	assert.True(t, f.optedIn(t))
}

// The store pool has one connection, so a decision that read outside the write
// transaction would never return. The wiring that decorates authorization
// (request tracing, test identities) must not introduce such a read.
func TestDesktopSettings_DecoratedWiringStaysInTheTransaction(t *testing.T) {
	for name, configure := range map[string]func(*ServerConfig){
		"perf trace": func(cfg *ServerConfig) { cfg.PerfTrace = true },
		"test identities": func(cfg *ServerConfig) {
			cfg.HubID, cfg.HubIDPinned, cfg.EnableTestIdentities = "hub-test", true, true
			cfg.TestMode = TestModeConfig{
				Level: TestModeMember, HubID: "hub-test", MarkerHubID: "hub-test",
				HubClass: config.HubClassTest, MarkerClass: config.HubClassTest,
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDesktopSettingsFixture(t)
			cfg := testServerConfig()
			configure(&cfg)
			srv, err := New(cfg, f.st)
			require.NoError(t, err)
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
			waitUserScopedDataSweep(t, srv)
			enableHubExperiments(t, srv, f.st, map[string]bool{experiments.Desktops: true})
			f.srv = srv

			pool, ok := f.st.(interface{ DB() *sql.DB })
			require.True(t, ok)
			require.Equal(t, 1, pool.DB().Stats().MaxOpenConnections)

			done := make(chan []int, 1)
			go func() {
				done <- []int{
					f.put(t, "owner", enableBody).Code,
					f.get(t, "owner").Code,
					f.put(t, "owner", disableBody).Code,
					f.put(t, "member", enableBody).Code,
				}
			}()
			select {
			case codes := <-done:
				assert.Equal(t, []int{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusForbidden}, codes)
			case <-time.After(30 * time.Second):
				t.Fatal("a decision read outside the transaction")
			}
		})
	}
}
