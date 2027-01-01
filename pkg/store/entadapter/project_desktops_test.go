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

package entadapter

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestProjectDesktopsOptIn_UpdateProjectPreservesStoredValue(t *testing.T) {
	ctx := context.Background()
	s := newTestCompositeStore(t)
	p := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p", Labels: map[string]string{"keep": "1"}}
	require.NoError(t, s.CreateProject(ctx, p))
	stale := *p
	stale.Labels = map[string]string{store.ProjectLabelDesktops: "true", "keep": "1"}

	// A caller cannot opt in through the generic writer.
	require.NoError(t, s.UpdateProject(ctx, &stale))
	got, err := s.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"keep": "1"}, got.Labels)
	assert.Equal(t, got.Labels, stale.Labels, "the caller holds what was stored")

	require.NoError(t, s.SetProjectDesktopsOptIn(ctx, p.ID, false, true))
	// Stale, cleared and nil maps all keep the stored key.
	for _, labels := range []map[string]string{{"other": "2"}, {}, nil, {store.ProjectLabelDesktops: "false"}} {
		cur, err := s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		cur.Labels = labels
		require.NoError(t, s.UpdateProject(ctx, cur))
		got, err = s.GetProject(ctx, p.ID)
		require.NoError(t, err)
		assert.Equal(t, "true", got.Labels[store.ProjectLabelDesktops], "labels %v", labels)
	}
}

func TestSetProjectDesktopsOptIn(t *testing.T) {
	ctx := context.Background()
	s := newTestCompositeStore(t)
	p := &store.Project{ID: uuid.NewString(), Name: "p", Slug: "p", Labels: map[string]string{"keep": "1", store.ProjectLabelDesktops: "TRUE"}}
	require.NoError(t, s.CreateProject(ctx, p))

	require.ErrorIs(t, s.SetProjectDesktopsOptIn(ctx, p.ID, false, false), store.ErrVersionConflict)
	require.NoError(t, s.SetProjectDesktopsOptIn(ctx, p.ID, true, false))
	got, err := s.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"keep": "1"}, got.Labels)

	require.ErrorIs(t, s.SetProjectDesktopsOptIn(ctx, p.ID, true, true), store.ErrVersionConflict)
	require.NoError(t, s.SetProjectDesktopsOptIn(ctx, p.ID, false, true))
	got, err = s.GetProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "true", got.Labels[store.ProjectLabelDesktops])
	require.ErrorIs(t, s.SetProjectDesktopsOptIn(ctx, uuid.NewString(), false, true), store.ErrNotFound)
}

func TestLockUserRowForShare(t *testing.T) {
	ctx := context.Background()
	s := newTestCompositeStore(t)
	u := &store.User{ID: uuid.NewString(), Email: "share@example.com", DisplayName: "s", Role: "member", Status: "active"}
	require.NoError(t, s.CreateUser(ctx, u))

	require.ErrorIs(t, s.LockUserRowForShare(ctx, u.ID), store.ErrInvalidInput, "outside a transaction")
	require.NoError(t, s.WithTx(ctx, func(tx store.Store) error {
		return tx.LockUserRowForShare(ctx, u.ID)
	}))
	err := s.WithTx(ctx, func(tx store.Store) error {
		return tx.LockUserRowForShare(ctx, uuid.NewString())
	})
	require.ErrorIs(t, err, store.ErrNotFound)
}
