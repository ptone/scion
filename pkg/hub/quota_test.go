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
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// lockingStoreWrapper wraps a real store.Store and overrides the
// TryAdvisoryLockObject method with a proper mutex-based implementation,
// making advisory locks effective on SQLite (where they are normally no-ops).
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Helper to create a QuotaService backed by a real (migrated) test store
// wrapped with effective advisory locking.
// ---------------------------------------------------------------------------

// ===========================================================================
// CRITICAL ACCEPTANCE TEST: 100 parallel creates against a limit of 10
// ===========================================================================

func TestQuotaConcurrency_100Creates_Limit10(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	// Seed a limit definition with DefaultValue=10.
	seedLimit(t, s, "max_agents_per_project", 10)

	const (
		goroutines = 100
		limit      = 10
	)

	var (
		successes atomic.Int64
		failures  atomic.Int64
		retries   atomic.Int64
	)

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			resourceID := fmt.Sprintf("agent-%d", idx)

			// Retry loop for lock contention.
			for attempt := 0; attempt < 200; attempt++ {
				err := qs.CheckAndReserve(ctx, "max_agents_per_project", "user-1", "project", "project-1", resourceID)
				if err == nil {
					successes.Add(1)
					return
				}
				if errors.Is(err, store.ErrQuotaExceeded) {
					failures.Add(1)
					return
				}
				if errors.Is(err, ErrQuotaLockContention) {
					retries.Add(1)
					continue // retry
				}
				// Unexpected error
				t.Errorf("goroutine %d: unexpected error: %v", idx, err)
				failures.Add(1)
				return
			}
			// Exhausted retries
			t.Errorf("goroutine %d: exhausted retries due to lock contention", 0)
			failures.Add(1)
		}(i)
	}

	wg.Wait()

	t.Logf("successes=%d failures=%d retries=%d", successes.Load(), failures.Load(), retries.Load())

	assert.Equal(t, int64(limit), successes.Load(), "exactly %d reservations should succeed", limit)
	assert.Equal(t, int64(goroutines-limit), failures.Load(), "remaining should fail with ErrQuotaExceeded")
}

// ===========================================================================
// Merge rule tests
// ===========================================================================

func TestResolveEffectiveLimit_UserInGroupsMostGenerousWins(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)

	groupA := uuid.NewString()
	groupB := uuid.NewString()
	userID := uuid.NewString()

	// Create user and groups.
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "Test User", Role: "member", Status: "active"}))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{ID: groupA, Name: "Group A", Slug: "group-a-" + groupA[:8]}))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{ID: groupB, Name: "Group B", Slug: "group-b-" + groupB[:8]}))

	// Add user to both groups.
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: groupA, MemberType: "user", MemberID: userID, Role: "member"}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: groupB, MemberType: "user", MemberID: userID, Role: "member"}))

	// Group A gets limit 5, group B gets limit 50.
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupA, store.QuotaScopeSystem, "", 5)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupB, store.QuotaScopeSystem, "", 50)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(50), effective, "most generous group binding (50) should win")
}

func TestResolveEffectiveLimit_UserOverridesGroup(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)

	groupC := uuid.NewString()
	userID := uuid.NewString()

	// Create user and group.
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "Test User", Role: "member", Status: "active"}))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{ID: groupC, Name: "Group C", Slug: "group-c-" + groupC[:8]}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: groupC, MemberType: "user", MemberID: userID, Role: "member"}))

	// Group binding: 50
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupC, store.QuotaScopeSystem, "", 50)
	// User-specific binding: 100
	seedBinding(t, s, def.ID, store.EntitlementSubjectUser, userID, store.QuotaScopeSystem, "", 100)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(100), effective, "user-specific binding (100) should win over group (50)")
}

func TestResolveEffectiveLimit_SystemDefault(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)

	// System default binding: 10
	seedBinding(t, s, def.ID, store.EntitlementSubjectSystemDefault, "", store.QuotaScopeSystem, "", 10)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, "user-3", store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(10), effective, "system default (10) should apply when no user/group binding exists")
}

func TestResolveEffectiveLimit_NoBindingDefaultValueZero(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0) // DefaultValue=0 → unlimited

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, "user-4", store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), effective, "no binding + DefaultValue=0 should return 0 (unlimited)")
}

func TestResolveEffectiveLimit_NoBindingDefaultValuePositive(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 10) // DefaultValue=10

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, "user-5", store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(10), effective, "no binding + DefaultValue=10 should return 10")
}

// ===========================================================================
// CheckAndReserve unit tests
// ===========================================================================

func TestCheckAndReserve_NoLimitDefined(t *testing.T) {
	qs, _ := newTestQuotaService(t)
	ctx := context.Background()

	// No limit definition exists — should return nil (no enforcement).
	err := qs.CheckAndReserve(ctx, "nonexistent_limit", "user-1", "project", "p1", "r1")
	assert.NoError(t, err)
}

func TestCheckAndReserve_UnlimitedDefaultValue(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	// DefaultValue=0 → unlimited
	seedLimit(t, s, "unlimited_limit", 0)

	err := qs.CheckAndReserve(ctx, "unlimited_limit", "user-1", "project", "p1", "r1")
	assert.NoError(t, err)
}

func TestCheckAndReserve_ExceedsQuota(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	seedLimit(t, s, "max_test", 2)

	// Reserve 2 resources — should succeed.
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r1"))
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r2"))

	// Third should fail.
	err := qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r3")
	assert.ErrorIs(t, err, store.ErrQuotaExceeded)
}

// ===========================================================================
// Release tests
// ===========================================================================

func TestRelease_DecreasesCount(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	seedLimit(t, s, "max_test", 5)

	// Create 5 reservations.
	for i := 0; i < 5; i++ {
		err := qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", fmt.Sprintf("r-%d", i))
		require.NoError(t, err)
	}

	// Quota full — next should fail.
	err := qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r-overflow")
	require.ErrorIs(t, err, store.ErrQuotaExceeded)

	// Release 2.
	qs.Release(ctx, "max_test", "r-0")
	qs.Release(ctx, "max_test", "r-1")

	// Now we should be able to reserve 2 more.
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r-5"))
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r-6"))

	// But not a third.
	err = qs.CheckAndReserve(ctx, "max_test", "user-1", "project", "p1", "r-7")
	assert.ErrorIs(t, err, store.ErrQuotaExceeded)
}

func TestRelease_Idempotent(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	seedLimit(t, s, "max_test", 5)

	// Release a non-existent reservation — should be a no-op (no panic/error).
	qs.Release(ctx, "max_test", "nonexistent-resource")
	// Call again to confirm idempotency.
	qs.Release(ctx, "max_test", "nonexistent-resource")
}

// nilLimitDefStoreWrapper wraps a real store.Store and makes
// GetLimitDefinitionByName return (nil, nil) instead of delegating. No
// shipped store.Store implementation does this today, but the interface
// does not rule it out, and Reserve/Release both used the returned pointer
// immediately after the error check without confirming it was non-nil.
type nilLimitDefStoreWrapper struct {
	store.Store
}

func (nilLimitDefStoreWrapper) GetLimitDefinitionByName(context.Context, string) (*store.LimitDefinition, error) {
	return nil, nil
}

// TestReserve_NilLimitDefinitionNoEnforcement is a defensive-nil-check
// regression test: if GetLimitDefinitionByName returns a nil
// *LimitDefinition with a nil error, Reserve must treat it the same as "no
// limit defined" (no enforcement) instead of dereferencing the nil pointer.
func TestReserve_NilLimitDefinitionNoEnforcement(t *testing.T) {
	qs, s := newTestQuotaService(t)
	qs.store = nilLimitDefStoreWrapper{Store: s}
	ctx := context.Background()

	created, err := qs.Reserve(ctx, "max_test", "user-1", "project", "p1", "r-1")
	require.NoError(t, err)
	assert.False(t, created)
}

// TestRelease_NilLimitDefinitionNoOp is the Release-side twin of
// TestReserve_NilLimitDefinitionNoEnforcement: a nil *LimitDefinition with a
// nil error must be treated as "nothing to release", not dereferenced.
func TestRelease_NilLimitDefinitionNoOp(t *testing.T) {
	qs, s := newTestQuotaService(t)
	qs.store = nilLimitDefStoreWrapper{Store: s}
	ctx := context.Background()

	qs.Release(ctx, "max_test", "r-1")
}

// ===========================================================================
// Unlimited merge rule tests
// ===========================================================================

func TestResolveEffectiveLimit_UnlimitedBindingWins(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 10)

	groupA := uuid.NewString()
	userID := uuid.NewString()

	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "Test User", Role: "member", Status: "active"}))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{ID: groupA, Name: "Group U", Slug: "group-u-" + groupA[:8]}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: groupA, MemberType: "user", MemberID: userID, Role: "member"}))

	// User has finite binding (50), but their group grants unlimited (0).
	// Unlimited should always win because it is the most generous.
	seedBinding(t, s, def.ID, store.EntitlementSubjectUser, userID, store.QuotaScopeSystem, "", 50)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupA, store.QuotaScopeSystem, "", 0)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), effective, "unlimited binding (Value=0) should win over finite binding (Value=50)")
}

func TestResolveEffectiveLimit_UnlimitedGroupBindingWins(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 10)

	groupA := uuid.NewString()
	userID := uuid.NewString()

	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "Test User", Role: "member", Status: "active"}))
	require.NoError(t, s.CreateGroup(ctx, &store.Group{ID: groupA, Name: "Group A", Slug: "group-a-" + groupA[:8]}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{GroupID: groupA, MemberType: "user", MemberID: userID, Role: "member"}))

	// User has finite binding (50), group has unlimited binding (0).
	// Unlimited should win across the merge.
	seedBinding(t, s, def.ID, store.EntitlementSubjectUser, userID, store.QuotaScopeSystem, "", 50)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupA, store.QuotaScopeSystem, "", 0)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), effective, "unlimited group binding (Value=0) should win over finite user binding (Value=50)")
}

func TestResolveEffectiveLimit_NegativeValueMeansUnlimited(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 10)

	userID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{ID: userID, Email: userID + "@test.com", DisplayName: "Test User", Role: "member", Status: "active"}))

	// Negative value also means unlimited.
	seedBinding(t, s, def.ID, store.EntitlementSubjectUser, userID, store.QuotaScopeSystem, "", -1)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), effective, "negative binding value should be treated as unlimited")
}

func TestCheckAndReserve_UnlimitedBindingSkipsEnforcement(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	// Default is 2, but user has unlimited binding.
	def := seedLimit(t, s, "max_test_unlimited", 2)

	userID := "user-unlimited"
	seedBinding(t, s, def.ID, store.EntitlementSubjectUser, userID, store.QuotaScopeSystem, "", 0)

	// Should be able to create many resources without hitting quota.
	for i := 0; i < 20; i++ {
		err := qs.CheckAndReserve(ctx, "max_test_unlimited", userID, "project", "p1", fmt.Sprintf("r-%d", i))
		require.NoError(t, err, "reservation %d should succeed with unlimited binding", i)
	}
}

// ===========================================================================
// Lock contention tests
// ===========================================================================

func TestCheckAndReserve_LockContentionReturnsRetryableError(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	seedLimit(t, s, "max_test_lock", 10)

	// Get the underlying locking wrapper to pre-acquire the lock.
	wrapper := qs.store.(*lockingStoreWrapper)
	objID := store.StableProjectHash("p1")
	acquired, release, err := wrapper.TryAdvisoryLockObject(ctx, store.LockQuotaEnforcement, objID)
	require.NoError(t, err)
	require.True(t, acquired, "should acquire lock in test setup")
	defer func() { _ = release() }()

	// Now CheckAndReserve should fail with ErrQuotaLockContention.
	err = qs.CheckAndReserve(ctx, "max_test_lock", "user-1", "project", "p1", "r1")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuotaLockContention, "should return ErrQuotaLockContention when lock is held")
}

// ===========================================================================
// Scope matching tests
// ===========================================================================

func TestCheckAndReserve_ScopesAreIndependent(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	seedLimit(t, s, "max_agents_per_project", 2)

	// Fill quota for project-1.
	require.NoError(t, qs.CheckAndReserve(ctx, "max_agents_per_project", "user-1", "project", "project-1", "a1"))
	require.NoError(t, qs.CheckAndReserve(ctx, "max_agents_per_project", "user-1", "project", "project-1", "a2"))
	require.ErrorIs(t, qs.CheckAndReserve(ctx, "max_agents_per_project", "user-1", "project", "project-1", "a3"), store.ErrQuotaExceeded)

	// project-2 should still have quota available.
	require.NoError(t, qs.CheckAndReserve(ctx, "max_agents_per_project", "user-1", "project", "project-2", "a4"))
}

// ptone/scion#1978: Release touches only the named limit. A resource that
// holds reservations under two limits keeps the other one.
func TestRelease_OnlyNamedLimit(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	a := seedLimit(t, s, "max_test_a", 5)
	b := seedLimit(t, s, "max_test_b", 5)
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test_a", "user-1", "project", "p1", "shared-resource"))
	require.NoError(t, qs.CheckAndReserve(ctx, "max_test_b", "user-1", "project", "p1", "shared-resource"))

	qs.Release(ctx, "max_test_a", "shared-resource")

	heldA, err := s.HasActiveReservation(ctx, a.ID, "shared-resource")
	require.NoError(t, err)
	heldB, err := s.HasActiveReservation(ctx, b.ID, "shared-resource")
	require.NoError(t, err)
	assert.False(t, heldA, "the named limit's reservation is released")
	assert.True(t, heldB, "another limit's reservation for the same resource is kept")

	// Unknown limit names are a no-op.
	qs.Release(ctx, "no-such-limit", "shared-resource")
	heldB, err = s.HasActiveReservation(ctx, b.ID, "shared-resource")
	require.NoError(t, err)
	assert.True(t, heldB)
}

// ===========================================================================
// Effective (nested) group quota resolution tests (ptone/scion#9272)
// ===========================================================================

func seedQuotaUser(t *testing.T, s store.Store) string {
	t.Helper()
	uid := uuid.NewString()
	require.NoError(t, s.CreateUser(context.Background(), &store.User{
		ID:          uid,
		Email:       uid + "@test.com",
		DisplayName: "Quota User",
		Role:        "member",
		Status:      "active",
	}))
	return uid
}

func seedQuotaGroup(t *testing.T, s store.Store, name string) string {
	t.Helper()
	gid := uuid.NewString()
	require.NoError(t, s.CreateGroup(context.Background(), &store.Group{
		ID:        gid,
		Name:      name,
		Slug:      name + "-" + gid[:8],
		GroupType: store.GroupTypeExplicit,
	}))
	return gid
}

func seedTokenBinding(t *testing.T, s store.Store, limitDefID, subjectType, subjectID, scopeType, scopeID string, value int64, action string) {
	t.Helper()
	var tokenAction *string
	if action != "" {
		tokenAction = &action
	}
	_, err := s.CreateEntitlementBinding(context.Background(), &store.EntitlementBinding{
		LimitDefinitionID: limitDefID,
		SubjectType:       subjectType,
		SubjectID:         subjectID,
		ScopeType:         scopeType,
		ScopeID:           scopeID,
		Value:             value,
		TokenAction:       tokenAction,
		CreatedBy:         "test",
	})
	require.NoError(t, err)
}

func TestResolveEffectiveLimit_NestedGroupMembership(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	// Default is 0 (unlimited): a nested member previously escaped the parent
	// group's finite cap because GetUserGroups saw only direct memberships.
	def := seedLimit(t, s, "max_agents_per_project", 0)
	tokenDef := seedLimit(t, s, store.LimitLLMTokensPerUserDay, 0)

	userID := seedQuotaUser(t, s)
	leaf := seedQuotaGroup(t, s, "leaf")
	mid := seedQuotaGroup(t, s, "mid")
	root := seedQuotaGroup(t, s, "root")

	// user -> leaf -> mid -> root
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: leaf, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: mid, MemberType: store.GroupMemberTypeGroup, MemberID: leaf, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: root, MemberType: store.GroupMemberTypeGroup, MemberID: mid, Role: store.GroupMemberRoleMember,
	}))

	// Only root carries per-member bindings.
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, root, store.QuotaScopeSystem, "", 2)
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, root, store.QuotaScopeSystem, "", 1000, store.TokenActionSuspendAndPause)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeProject, "proj-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), effective, "nested member must inherit ancestor group limit")

	// End-to-end Reserve enforcement against the inherited cap of 2.
	require.NoError(t, qs.CheckAndReserve(ctx, "max_agents_per_project", userID, store.QuotaScopeProject, "proj-1", "a1"))
	require.NoError(t, qs.CheckAndReserve(ctx, "max_agents_per_project", userID, store.QuotaScopeProject, "proj-1", "a2"))
	assert.ErrorIs(t, qs.CheckAndReserve(ctx, "max_agents_per_project", userID, store.QuotaScopeProject, "proj-1", "a3"), store.ErrQuotaExceeded)

	// Per-member token budget path (loadSubjectBindings) must also resolve nested groups.
	capVal, action, err := qs.ResolveEffectiveTokenLimit(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(1000), capVal)
	assert.Equal(t, store.TokenActionSuspendAndPause, action)
}

func TestResolveEffectiveLimit_OverlappingNestedGroupsMostGenerousWins(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)
	tokenDef := seedLimit(t, s, store.LimitLLMTokensPerUserDay, 0)

	userID := seedQuotaUser(t, s)
	childA := seedQuotaGroup(t, s, "child-a")
	parentA := seedQuotaGroup(t, s, "parent-a")
	childB := seedQuotaGroup(t, s, "child-b")
	parentB := seedQuotaGroup(t, s, "parent-b")

	// user -> childA -> parentA (cap 5)
	// user -> childB -> parentB (cap 50)
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: childA, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parentA, MemberType: store.GroupMemberTypeGroup, MemberID: childA, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: childB, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parentB, MemberType: store.GroupMemberTypeGroup, MemberID: childB, Role: store.GroupMemberRoleMember,
	}))

	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, parentA, store.QuotaScopeSystem, "", 5)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, parentB, store.QuotaScopeSystem, "", 50)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, childA, store.QuotaScopeSystem, "", 10)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(50), effective, "most generous binding across direct and nested groups must win")

	// Token budget tie-breaking across two nested parents: same cap (2000),
	// more permissive action (notify_only > suspend_and_pause) must win.
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, parentA, store.QuotaScopeSystem, "", 2000, store.TokenActionSuspendAndPause)
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, parentB, store.QuotaScopeSystem, "", 2000, store.TokenActionNotifyOnly)

	capVal, action, err := qs.ResolveEffectiveTokenLimit(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(2000), capVal)
	assert.Equal(t, store.TokenActionNotifyOnly, action, "more permissive token action must win on tie across nested groups")

	// Adding an unlimited (0) binding on an ancestor of parentA beats all finite bindings.
	grandparentA := seedQuotaGroup(t, s, "grandparent-a")
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: grandparentA, MemberType: store.GroupMemberTypeGroup, MemberID: parentA, Role: store.GroupMemberRoleMember,
	}))
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, grandparentA, store.QuotaScopeSystem, "", 0)
	effective, err = qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), effective, "unlimited binding on nested ancestor must win over finite bindings")
}

func TestResolveEffectiveLimit_DiamondMembership(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)
	tokenDef := seedLimit(t, s, store.LimitLLMTokensPerUserDay, 0)

	userID := seedQuotaUser(t, s)
	left := seedQuotaGroup(t, s, "diamond-left")
	right := seedQuotaGroup(t, s, "diamond-right")
	top := seedQuotaGroup(t, s, "diamond-top")

	// Diamond: user -> left -> top AND user -> right -> top.
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: left, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: right, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: top, MemberType: store.GroupMemberTypeGroup, MemberID: left, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: top, MemberType: store.GroupMemberTypeGroup, MemberID: right, Role: store.GroupMemberRoleMember,
	}))

	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, left, store.QuotaScopeSystem, "", 5)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, right, store.QuotaScopeSystem, "", 10)
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, top, store.QuotaScopeSystem, "", 25)
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, top, store.QuotaScopeSystem, "", 5000, store.TokenActionPauseNew)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(25), effective)

	capVal, action, err := qs.ResolveEffectiveTokenLimit(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(5000), capVal)
	assert.Equal(t, store.TokenActionPauseNew, action)
}

func TestResolveEffectiveLimit_CyclicGroupGraph(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 0)
	tokenDef := seedLimit(t, s, store.LimitLLMTokensPerUserDay, 0)

	userID := seedQuotaUser(t, s)
	groupA := seedQuotaGroup(t, s, "cycle-a")
	groupB := seedQuotaGroup(t, s, "cycle-b")
	groupC := seedQuotaGroup(t, s, "cycle-c")

	// Cycle: user -> A -> B -> C -> A.
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupA, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupB, MemberType: store.GroupMemberTypeGroup, MemberID: groupA, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupC, MemberType: store.GroupMemberTypeGroup, MemberID: groupB, Role: store.GroupMemberRoleMember,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupA, MemberType: store.GroupMemberTypeGroup, MemberID: groupC, Role: store.GroupMemberRoleMember,
	}))

	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, groupC, store.QuotaScopeSystem, "", 7)
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, groupC, store.QuotaScopeSystem, "", 700, store.TokenActionSuspendAndPause)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(7), effective, "cyclic group graph must terminate and apply cycle member's binding")

	capVal, action, err := qs.ResolveEffectiveTokenLimit(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(700), capVal)
	assert.Equal(t, store.TokenActionSuspendAndPause, action)
}

func TestResolveEffectiveLimit_ExpiredDirectMembershipDoesNotInheritParent(t *testing.T) {
	qs, s := newTestQuotaService(t)
	ctx := context.Background()

	def := seedLimit(t, s, "max_agents_per_project", 10)

	userID := seedQuotaUser(t, s)
	child := seedQuotaGroup(t, s, "expired-child")
	parent := seedQuotaGroup(t, s, "expired-parent")

	past := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: child, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
		ExpiresAt: &past,
	}))
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: parent, MemberType: store.GroupMemberTypeGroup, MemberID: child, Role: store.GroupMemberRoleMember,
	}))

	// Parent grants 50, but user's direct membership in child is expired.
	seedBinding(t, s, def.ID, store.EntitlementSubjectGroup, parent, store.QuotaScopeSystem, "", 50)

	effective, err := qs.ResolveEffectiveLimit(ctx, def.ID, userID, store.QuotaScopeSystem, "")
	require.NoError(t, err)
	assert.Equal(t, int64(10), effective, "expired direct membership must not inherit parent group limit")
}

type quotaGroupErrStore struct {
	store.Store
	effectiveGroupsErr error
	groupBindingsErr   error
}

func (w *quotaGroupErrStore) GetEffectiveGroups(ctx context.Context, userID string) ([]string, error) {
	if w.effectiveGroupsErr != nil {
		return nil, w.effectiveGroupsErr
	}
	return w.Store.GetEffectiveGroups(ctx, userID)
}

func (w *quotaGroupErrStore) ListEntitlementBindingsForSubject(ctx context.Context, subjectType, subjectID string) ([]*store.EntitlementBinding, error) {
	if w.groupBindingsErr != nil && subjectType == store.EntitlementSubjectGroup {
		return nil, w.groupBindingsErr
	}
	return w.Store.ListEntitlementBindingsForSubject(ctx, subjectType, subjectID)
}

func TestLoadSubjectBindings_EffectiveGroupsErrorHandling(t *testing.T) {
	_, s := newTestQuotaService(t)
	ctx := context.Background()

	tokenDef := seedLimit(t, s, store.LimitLLMTokensPerUserDay, 0)
	userID := seedQuotaUser(t, s)
	groupA := seedQuotaGroup(t, s, "err-group")
	require.NoError(t, s.AddGroupMember(ctx, &store.GroupMember{
		GroupID: groupA, MemberType: store.GroupMemberTypeUser, MemberID: userID, Role: store.GroupMemberRoleMember,
	}))
	seedTokenBinding(t, s, tokenDef.ID, store.EntitlementSubjectGroup, groupA, store.QuotaScopeSystem, "", 1000, store.TokenActionPauseNew)

	dbErr := errors.New("database connection lost")

	t.Run("GetEffectiveGroups real store error fails closed in strict mode", func(t *testing.T) {
		errQS := &QuotaService{store: &quotaGroupErrStore{Store: s, effectiveGroupsErr: dbErr}}
		strictCache := newStrictTokenLimitEvalCache(errQS)
		_, _, err := strictCache.resolveByID(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
		require.ErrorIs(t, err, dbErr)

		// Non-strict cache preserves existing non-strict behaviour on monotonic raise path.
		nonStrictCache := newTokenLimitEvalCache(errQS)
		_, _, err = nonStrictCache.resolveByID(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
		require.NoError(t, err)
	})

	t.Run("ListEntitlementBindingsForSubject group real store error fails closed in strict mode", func(t *testing.T) {
		errQS := &QuotaService{store: &quotaGroupErrStore{Store: s, groupBindingsErr: dbErr}}
		strictCache := newStrictTokenLimitEvalCache(errQS)
		_, _, err := strictCache.resolveByID(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
		require.ErrorIs(t, err, dbErr)
	})

	t.Run("ErrNotFound and ErrInvalidInput treated as no groups in strict mode", func(t *testing.T) {
		for _, sentinel := range []error{store.ErrNotFound, store.ErrInvalidInput} {
			errQS := &QuotaService{store: &quotaGroupErrStore{Store: s, effectiveGroupsErr: sentinel}}
			strictCache := newStrictTokenLimitEvalCache(errQS)
			_, _, err := strictCache.resolveByID(ctx, tokenDef.ID, userID, store.QuotaScopeSystem, "")
			require.NoError(t, err)
		}
	})
}
