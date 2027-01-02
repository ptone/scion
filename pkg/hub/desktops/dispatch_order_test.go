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

// Ordering of "disable Desktops" against a pending Create's durable dispatch
// authorization (ptone/scion#13436), on the single-connection SQLite store.
// PostgreSQL row-lock contention is not exercised here.

package desktops

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const barrierWait = 10 * time.Second

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(barrierWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// setOptIn takes the same locks as the settings mutation.
func (e *intentEnv) setOptIn(expected, enabled bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), barrierWait)
	defer cancel()
	return e.st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockProjectForMembership(ctx, e.proj.ID); err != nil {
			return err
		}
		return tx.SetProjectDesktopsOptIn(ctx, e.proj.ID, expected, enabled)
	})
}

func (e *intentEnv) onlyDesktop(t *testing.T) *store.Desktop {
	t.Helper()
	rows, err := e.client.Desktop.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	d, err := e.st.GetDesktop(context.Background(), rows[0].ID)
	require.NoError(t, err)
	return d
}

func (e *intentEnv) cleanupItems(t *testing.T, principal string) []any {
	t.Helper()
	resp := e.doJSON(t, http.MethodGet, "/api/v1/projects/"+e.proj.ID+"/desktop-cleanup", principal, store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	items, ok := decodeBody(t, resp)["items"].([]any)
	require.True(t, ok)
	return items
}

// Disable commits after the charge and before the dispatch authorization: no
// dispatch is authorized, the pre-dispatch hold is settled, and neither a
// retry nor a re-enable revives the stale intent.
func TestDispatchOrder_DisableFirstAuthorizesNothing(t *testing.T) {
	env := newIntentEnv(t, 4)
	entered, release := make(chan struct{}), make(chan struct{})
	env.handler.SetAfterBudgetAdmitHook(func(string, string) {
		close(entered)
		<-release
	})
	req := CreateDesktopRequest{Name: "Held", RequestID: "req-held"}
	answered := make(chan *http.Response, 1)
	go func() { answered <- env.create(t, "owner-1", req) }()
	waitFor(t, entered, "create to hold its charge")

	require.NoError(t, env.setOptIn(true, false))
	close(release)

	var resp *http.Response
	select {
	case resp = <-answered:
	case <-time.After(barrierWait):
		t.Fatal("create did not answer")
	}
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Zero(t, env.fa.creates.Load(), "no dispatch after disable")
	d := env.onlyDesktop(t)
	assert.True(t, d.CapacityReleased)
	assert.Equal(t, store.DesktopDispatchNone, d.DispatchState)
	_, _, held := env.ledger.snapshot()
	assert.Zero(t, held, "the pre-dispatch charge is released")

	env.handler.SetAfterBudgetAdmitHook(nil)
	resp = env.create(t, "owner-1", req)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()
	require.NoError(t, env.setOptIn(false, true))
	resp = env.create(t, "owner-1", req)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, "the stale intent keeps its refusal")
	_ = resp.Body.Close()
	assert.Zero(t, env.fa.creates.Load())
}

// The dispatch authorization waits behind an open disable transaction and
// then observes the committed setting.
func TestDispatchOrder_AuthorizationWaitsForOpenDisable(t *testing.T) {
	env := newIntentEnv(t, 4)
	atHook, releaseHook := make(chan struct{}), make(chan struct{})
	env.handler.SetAfterBudgetAdmitHook(func(string, string) {
		close(atHook)
		<-releaseHook
	})
	answered := make(chan *http.Response, 1)
	go func() {
		answered <- env.create(t, "owner-1", CreateDesktopRequest{Name: "Waits", RequestID: "req-waits"})
	}()
	waitFor(t, atHook, "create to hold its charge")

	ctx, cancel := context.WithTimeout(context.Background(), barrierWait)
	defer cancel()
	require.NoError(t, env.st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockProjectForMembership(ctx, env.proj.ID); err != nil {
			return err
		}
		close(releaseHook)
		// The create now queues for the only connection.
		select {
		case <-answered:
			t.Error("create answered while the disable transaction was open")
		case <-time.After(200 * time.Millisecond):
		}
		return tx.SetProjectDesktopsOptIn(ctx, env.proj.ID, true, false)
	}))

	select {
	case resp := <-answered:
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		_ = resp.Body.Close()
	case <-time.After(barrierWait):
		t.Fatal("create did not answer")
	}
	assert.Zero(t, env.fa.creates.Load())
}

// The dispatch was authorized first: no lock is held across broker I/O (the
// disable commits while the broker call is in flight), the late reply is
// recorded, access is refused while off, and the charge and cleanup listing
// stay until a confirmed delete.
func TestDispatchOrder_DispatchFirstKeepsChargeUntilConfirmedDelete(t *testing.T) {
	env := newIntentEnv(t, 4)
	sent, release := make(chan struct{}), make(chan struct{})
	env.fa.beforeSend = func(desktop.CreateSpec) {
		close(sent)
		<-release
	}
	answered := make(chan *http.Response, 1)
	go func() {
		answered <- env.create(t, "owner-1", CreateDesktopRequest{Name: "Sent", RequestID: "req-sent"})
	}()
	waitFor(t, sent, "the broker call to start")

	require.NoError(t, env.setOptIn(true, false), "disable commits during broker I/O")
	close(release)
	select {
	case resp := <-answered:
		_ = resp.Body.Close()
	case <-time.After(barrierWait):
		t.Fatal("create did not answer")
	}

	assert.EqualValues(t, 1, env.fa.creates.Load(), "no second launch")
	assert.Zero(t, env.fa.deleteCalls.Load(), "no automatic delete")
	d := env.onlyDesktop(t)
	assert.Equal(t, store.DesktopDispatchConfirmed, d.DispatchState)
	assert.Nil(t, d.DeletedAt)
	assert.False(t, d.CapacityReleased)
	_, _, held := env.ledger.snapshot()
	assert.Equal(t, 1, held, "the charge stays until confirmed absence")

	for _, path := range []string{"", "/stream"} {
		resp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+d.ID+path, "owner-1", store.DesktopPrincipalHuman, nil)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "access while off: %q", path)
		_ = resp.Body.Close()
	}
	require.Len(t, env.cleanupItems(t, "owner-1"), 1)
	assert.Empty(t, env.cleanupItems(t, "someone-else"), "only rows the caller may delete")

	// A failed teardown stays listed and keeps its charge; the retry releases.
	lost := errors.New("broker unreachable")
	env.fa.deleteErr.Store(&lost)
	resp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()
	items := env.cleanupItems(t, "owner-1")
	require.Len(t, items, 1)
	assert.Equal(t, map[string]any{"id": d.ID, "name": "Sent", "cleanup_state": CleanupStatePending}, items[0])
	_, _, held = env.ledger.snapshot()
	assert.Equal(t, 1, held)

	env.fa.deleteErr.Store(nil)
	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	assert.Empty(t, env.cleanupItems(t, "owner-1"))
	_, _, held = env.ledger.snapshot()
	assert.Zero(t, held)
}

// A retry of an attempt whose outcome is unknown, racing a disable, sends
// nothing more and keeps the charge.
func TestDispatchOrder_UncertainRetryAfterDisableKeepsCharge(t *testing.T) {
	env := newIntentEnv(t, 4)
	env.fa.loseReply = func() error { return errors.New("reply lost") }
	req := CreateDesktopRequest{Name: "Lost", RequestID: "req-lost"}
	resp := env.create(t, "owner-1", req)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	require.EqualValues(t, 1, env.fa.creates.Load())

	// Disable lands after the route's own opt-in check, so only the dispatch
	// authorization can refuse.
	env.handler.SetAfterBudgetAdmitHook(nil)
	env.fa.onPlacement = func(string) { require.NoError(t, env.setOptIn(true, false)) }
	resp = env.create(t, "owner-1", req)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_ = resp.Body.Close()

	assert.EqualValues(t, 1, env.fa.creates.Load(), "no second send")
	d := env.onlyDesktop(t)
	assert.Equal(t, store.DesktopDispatchAttempted, d.DispatchState)
	assert.False(t, d.CapacityReleased)
	_, _, held := env.ledger.snapshot()
	assert.Equal(t, 1, held)
	require.Len(t, env.cleanupItems(t, "owner-1"), 1)
}

// project_desktops_not_eligible goes only to a caller who may configure.
func TestDenialOrder_NotEligibleReservedForConfigurators(t *testing.T) {
	env := newIntentEnv(t, 2)
	require.NoError(t, env.setOptIn(true, false))
	path := "/api/v1/projects/" + env.proj.ID + "/desktops"

	get := func() (int, string) {
		resp := env.doJSON(t, http.MethodGet, path, "owner-1", store.DesktopPrincipalHuman, nil)
		return resp.StatusCode, errCode(decodeBody(t, resp))
	}
	status, code := get()
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "project_desktops_not_eligible", code)

	env.deps.canConfigure = func(context.Context, *store.Project) bool { return false }
	status, code = get()
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "forbidden", code)

	// An unreadable project answers exactly like a missing one.
	env.deps.denyProjectAccess("owner-1")
	resp := env.doJSON(t, http.MethodGet, path, "owner-1", store.DesktopPrincipalHuman, nil)
	hidden := decodeBody(t, resp)
	missing := env.doJSON(t, http.MethodGet, "/api/v1/projects/00000000-0000-4000-8000-000000000000/desktops", "owner-1", store.DesktopPrincipalHuman, nil)
	assert.Equal(t, missing.StatusCode, resp.StatusCode)
	assert.Equal(t, decodeBody(t, missing)["_raw"], hidden["_raw"])
}

// DELETE needs project update and desktop ownership, not project read. A
// caller who cannot read the project and does not own the desktop gets the
// missing-desktop answer.
func TestDenialOrder_UpdateOnlyDeleteException(t *testing.T) {
	env := newIntentEnv(t, 2)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Box", RequestID: "req-box"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	d := env.onlyDesktop(t)
	del := func(id, principal string) (int, map[string]any) {
		resp := env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+id, principal, store.DesktopPrincipalHuman, nil)
		return resp.StatusCode, decodeBody(t, resp)
	}

	// A reader who does not own the desktop sees the real refusal.
	status, body := del(d.ID, "reader-2")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "owner_required", errCode(body))

	env.deps.updateOnly.Store("owner-1", struct{}{})
	env.deps.updateOnly.Store("other-2", struct{}{})
	status, body = del(d.ID, "other-2")
	missingStatus, missing := del("00000000-0000-4000-8000-000000000000", "other-2")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, missingStatus, status)
	assert.Equal(t, missing["_raw"], body["_raw"])
	assert.Nil(t, env.onlyDesktop(t).DeletedAt)

	// Ownership without update or read grants nothing.
	env.deps.updateOnly.Delete("owner-1")
	env.deps.denyProjectAccess("owner-1")
	status, body = del(d.ID, "owner-1")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, missing["_raw"], body["_raw"])

	env.deps.allowProjectAccess("owner-1")
	env.deps.updateOnly.Store("owner-1", struct{}{})
	status, body = del(d.ID, "owner-1")
	assert.Equal(t, http.StatusOK, status, body["_raw"])
}

// callRecorder records the order of the dispatch-authorization calls made on
// each transaction.
type callRecorder struct {
	store.Store
	mu  *sync.Mutex
	txs *[][]string
}

func (r callRecorder) WithTx(ctx context.Context, fn func(store.Store) error) error {
	return r.Store.WithTx(ctx, func(tx store.Store) error {
		rec := &txRecorder{Store: tx}
		err := fn(rec)
		r.mu.Lock()
		defer r.mu.Unlock()
		*r.txs = append(*r.txs, rec.calls)
		return err
	})
}

type txRecorder struct {
	store.Store
	calls []string
}

func (r *txRecorder) LockProjectForMembership(ctx context.Context, id string) error {
	r.calls = append(r.calls, "LockProjectForMembership")
	return r.Store.LockProjectForMembership(ctx, id)
}

func (r *txRecorder) GetProject(ctx context.Context, id string) (*store.Project, error) {
	r.calls = append(r.calls, "GetProject")
	return r.Store.GetProject(ctx, id)
}

func (r *txRecorder) TransitionDesktop(ctx context.Context, id string, guard store.DesktopWriteGuard, t store.DesktopTransition) (*store.Desktop, error) {
	r.calls = append(r.calls, "TransitionDesktop")
	return r.Store.TransitionDesktop(ctx, id, guard, t)
}

// The dispatch authorization takes the project row lock before it reads the
// Desktops setting. SQLite serializes transactions anyway, so only the call
// order shows that the lock is there.
func TestDispatchOrder_LocksProjectBeforeReadingSetting(t *testing.T) {
	env := newIntentEnv(t, 2)
	var txs [][]string
	env.deps.setStore(callRecorder{Store: env.deps.Store(), mu: &sync.Mutex{}, txs: &txs})

	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Box", RequestID: "req-box"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()

	var authorizations [][]string
	for _, calls := range txs {
		if slices.Contains(calls, "GetProject") {
			authorizations = append(authorizations, calls)
		}
	}
	assert.Equal(t, [][]string{{"LockProjectForMembership", "GetProject", "TransitionDesktop"}}, authorizations)
}
