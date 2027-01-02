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

package desktopsettings

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// recorder is the store and the dependencies of one request; it records the
// order of the calls the handler makes.
type recorder struct {
	store.Store
	calls []string
	// eligibility answers successive ActorEligible calls.
	eligibility []any
	enabled     bool
}

func (r *recorder) record(call string) { r.calls = append(r.calls, call) }

func (r *recorder) WithTx(_ context.Context, fn func(store.Store) error) error { return fn(r) }

func (r *recorder) LockUserRowForShare(context.Context, string) error {
	r.record("LockUserRowForShare")
	return nil
}

func (r *recorder) LockProjectForMembership(context.Context, string) error {
	r.record("LockProjectForMembership")
	return nil
}

func (r *recorder) GetProject(context.Context, string) (*store.Project, error) {
	r.record("GetProject")
	p := &store.Project{ID: "p"}
	if r.enabled {
		p.Labels = map[string]string{store.ProjectLabelDesktops: "true"}
	}
	return p, nil
}

func (r *recorder) SetProjectDesktopsOptIn(_ context.Context, _ string, _, enabled bool) error {
	r.record("SetProjectDesktopsOptIn")
	r.enabled = enabled
	return nil
}

func (r *recorder) ActorEligible(_ context.Context, st store.Store, _ string) (bool, error) {
	r.record("ActorEligible")
	if st != store.Store(r) {
		return false, errors.New("eligibility read outside the transaction")
	}
	answer := r.eligibility[0]
	r.eligibility = r.eligibility[1:]
	if err, ok := answer.(error); ok {
		return false, err
	}
	return answer.(bool), nil
}

func (r *recorder) Authority(context.Context, store.Store, string, *store.Project) (Authority, error) {
	r.record("Authority")
	return Authority{CanRead: true, CanConfigure: true}, nil
}

func (r *recorder) Caller(context.Context) (string, bool)            { return "u", true }
func (r *recorder) CheckOrigin(*http.Request) bool                   { return true }
func (r *recorder) ExperimentEnabled() bool                          { return true }
func (r *recorder) FreshContext(ctx context.Context) context.Context { return ctx }
func (r *recorder) PublishProjectUpdated(context.Context, *store.Project) {
	r.record("PublishProjectUpdated")
}

type deps struct{ *recorder }

func (d deps) Store() store.Store { return d.recorder }

func TestHandle_EligibilityCallOrder(t *testing.T) {
	const (
		user    = "LockUserRowForShare"
		check   = "ActorEligible"
		project = "LockProjectForMembership"
	)
	read := []string{user, check, project, check, "GetProject", "Authority"}
	write := append(append([]string{}, read...), "SetProjectDesktopsOptIn", "GetProject", "PublishProjectUpdated")

	for name, tc := range map[string]struct {
		method      string
		eligibility []any
		status      int
		calls       []string
	}{
		"read":                           {http.MethodGet, []any{true, true}, http.StatusOK, read},
		"write":                          {http.MethodPut, []any{true, true}, http.StatusOK, write},
		"ineligible before project lock": {http.MethodPut, []any{false}, http.StatusForbidden, []string{user, check}},
		"ineligible after project lock":  {http.MethodPut, []any{true, false}, http.StatusForbidden, []string{user, check, project, check}},
		"fault before project lock":      {http.MethodGet, []any{store.ErrNotFound}, http.StatusInternalServerError, []string{user, check}},
		"fault after project lock":       {http.MethodPut, []any{true, store.ErrVersionConflict}, http.StatusInternalServerError, []string{user, check, project, check}},
	} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{eligibility: tc.eligibility}
			var body string
			if tc.method == http.MethodPut {
				body = `{"enabled":true,"expectedEnabled":false}`
			}
			rec := httptest.NewRecorder()
			Handle(deps{r}, rec, httptest.NewRequest(tc.method, "/", strings.NewReader(body)), "p")

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, tc.calls, r.calls)
		})
	}
}
