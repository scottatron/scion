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

package hub

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// fakeAdvisoryLocker emulates Postgres pg_try_advisory_lock(classid, objid)
// shared by several Hub replicas: two userOAuthLockers built on the same fake
// contend only through the "database".
type fakeAdvisoryLocker struct {
	mu   sync.Mutex
	held map[[2]int64]bool
	// tries counts TryAdvisoryLockObject calls.
	tries atomic.Int64
}

func newFakeAdvisoryLocker() *fakeAdvisoryLocker {
	return &fakeAdvisoryLocker{held: map[[2]int64]bool{}}
}

func (f *fakeAdvisoryLocker) TryAdvisoryLock(ctx context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
	return f.TryAdvisoryLockObject(ctx, key, 0)
}

func (f *fakeAdvisoryLocker) TryAdvisoryLockObject(_ context.Context, class store.AdvisoryLockKey, obj int32) (bool, func() error, error) {
	f.tries.Add(1)
	k := [2]int64{int64(class), int64(obj)}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held[k] {
		return false, func() error { return nil }, nil
	}
	f.held[k] = true
	return true, func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.held, k)
		return nil
	}, nil
}

func testLocker(l store.AdvisoryLocker) *userOAuthLocker {
	ul := newUserOAuthLocker(l, 0)
	ul.wait = 2 * time.Second
	ul.minBack = time.Millisecond
	ul.maxBack = 5 * time.Millisecond
	return ul
}

// Two "replicas" (separate in-process state) must never overlap on one user.
func TestUserOAuthLocker_CrossReplicaMutualExclusion(t *testing.T) {
	db := newFakeAdvisoryLocker()
	replicas := []*userOAuthLocker{testLocker(db), testLocker(db)}

	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := replicas[i%2].withLock(context.Background(), "user-1", func(context.Context) error {
				n := inside.Add(1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				inside.Add(-1)
				return nil
			})
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()
	assert.EqualValues(t, 1, maxInside.Load())
}

func TestUserOAuthLocker_DifferentUsersDoNotContend(t *testing.T) {
	ul := testLocker(newFakeAdvisoryLocker())
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = ul.withLock(context.Background(), "a", func(context.Context) error {
			close(started)
			<-done
			return nil
		})
	}()
	<-started
	err := ul.withLock(context.Background(), "b", func(context.Context) error { return nil })
	close(done)
	require.NoError(t, err)
}

func TestUserOAuthLocker_BusyWhenHeldElsewhere(t *testing.T) {
	db := newFakeAdvisoryLocker()
	holder, waiter := testLocker(db), testLocker(db)
	waiter.wait = 50 * time.Millisecond

	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = holder.withLock(context.Background(), "u", func(context.Context) error {
			close(started)
			<-done
			return nil
		})
	}()
	<-started
	called := false
	err := waiter.withLock(context.Background(), "u", func(context.Context) error { called = true; return nil })
	close(done)
	assert.ErrorIs(t, err, ErrOAuthBusy)
	assert.False(t, called, "fn must not run without the lock")
}

func TestUserOAuthLocker_ReleasesOnPanicAndError(t *testing.T) {
	db := newFakeAdvisoryLocker()
	ul := testLocker(db)

	assert.Panics(t, func() {
		_ = ul.withLock(context.Background(), "u", func(context.Context) error { panic("boom") })
	})
	assert.ErrorIs(t, ul.withLock(context.Background(), "u", func(context.Context) error { return assert.AnError }), assert.AnError)
	err := ul.withLock(context.Background(), "u", func(context.Context) error { return nil })
	assert.NoError(t, err, "lock must be free after a panic")

	db.mu.Lock()
	assert.Empty(t, db.held, "advisory lock leaked")
	db.mu.Unlock()
	ul.keyed.mu.Lock()
	assert.Empty(t, ul.keyed.m, "keyed mutex entry leaked")
	ul.keyed.mu.Unlock()
}

func TestUserOAuthLocker_ContextCancelIsNotBusy(t *testing.T) {
	db := newFakeAdvisoryLocker()
	holder, waiter := testLocker(db), testLocker(db)

	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		_ = holder.withLock(context.Background(), "u", func(context.Context) error {
			close(started)
			<-done
			return nil
		})
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	err := waiter.withLock(ctx, "u", func(context.Context) error { return nil })
	close(done)
	assert.ErrorIs(t, err, context.Canceled)
}

// Without an AdvisoryLocker (SQLite) the in-process mutex still serializes.
func TestUserOAuthLocker_NoAdvisoryLockerStillSerializes(t *testing.T) {
	ul := testLocker(nil)
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ul.withLock(context.Background(), "u", func(context.Context) error {
				n := inside.Add(1)
				if n > maxInside.Load() {
					maxInside.Store(n)
				}
				time.Sleep(time.Millisecond)
				inside.Add(-1)
				return nil
			})
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, maxInside.Load())
}

func TestUserOAuthLockHolders_LeavesPoolCapacity(t *testing.T) {
	for _, c := range []struct{ pool, want int }{{0, 2}, {1, 1}, {2, 1}, {5, 2}, {25, 12}, {200, 16}} {
		got := userOAuthLockHolders(c.pool)
		assert.Equal(t, c.want, got, "pool %d", c.pool)
		if c.pool > 1 {
			assert.Less(t, got, c.pool, "pool %d must keep a connection free for queries", c.pool)
		}
	}
}
