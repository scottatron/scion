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
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrOAuthBusy is returned when the per-user GitHub OAuth lock could not be
// acquired within the wait budget. HTTP callers map it to
// 503 github_oauth_busy with Retry-After: 1; the dispatcher skips token
// delivery for this attempt and retries.
var ErrOAuthBusy = errors.New("github oauth: per-user lock busy")

const (
	userOAuthLockWait       = 8 * time.Second
	userOAuthLockMinBackoff = 25 * time.Millisecond
	userOAuthLockMaxBackoff = 250 * time.Millisecond
	// userOAuthLockMaxHolders caps held advisory locks when the pool size is
	// unknown; it equals the cap for the default Postgres pool of 5.
	userOAuthLockDefaultHolders = 2
	userOAuthLockMaxHolders     = 16
)

// userOAuthLocker serializes connect/refresh/disconnect for one user across
// goroutines (in-process keyed mutex) and across Hub replicas (Postgres
// advisory lock LockGitHubUserOAuth, objid StableProjectHash(userID)).
// Upstream only exposes the non-blocking TryAdvisoryLockObject, so the
// cross-replica part is a jittered retry loop. When the store has no
// AdvisoryLocker (SQLite single-process) only the in-process mutex applies.
type userOAuthLocker struct {
	locker  store.AdvisoryLocker // may be nil
	wait    time.Duration
	minBack time.Duration
	maxBack time.Duration
	sem     chan struct{} // bounds pooled DB connections pinned by held locks
	keyed   keyedMutex
}

// userOAuthLockHolders sizes the held-lock limiter from the main DB pool. Each
// held advisory lock pins one pooled connection, so at most half the pool
// (rounded down, leaving at least half for the protected queries and scheduler
// locks) may be held at once.
func userOAuthLockHolders(maxOpenConns int) int {
	if maxOpenConns <= 0 {
		return userOAuthLockDefaultHolders
	}
	return min(userOAuthLockMaxHolders, max(1, (maxOpenConns-1)/2))
}

func newUserOAuthLocker(st any, maxOpenConns int) *userOAuthLocker {
	l, _ := st.(store.AdvisoryLocker)
	return &userOAuthLocker{
		locker:  l,
		wait:    userOAuthLockWait,
		minBack: userOAuthLockMinBackoff,
		maxBack: userOAuthLockMaxBackoff,
		sem:     make(chan struct{}, userOAuthLockHolders(maxOpenConns)),
		keyed:   keyedMutex{m: make(map[string]*keyedMutexEntry)},
	}
}

// withLock runs fn while holding the user's lock. Waiting for the lock is
// bounded by l.wait and yields ErrOAuthBusy on expiry; cancellation of ctx
// itself returns ctx.Err(). fn receives ctx unchanged (the wait budget does
// not bound the critical section). The lock is always released, including on
// panic.
func (l *userOAuthLocker) withLock(ctx context.Context, userID string, fn func(ctx context.Context) error) error {
	waitCtx, cancel := context.WithTimeout(ctx, l.wait)
	defer cancel()

	busy := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || waitCtx.Err() != nil {
			return ErrOAuthBusy
		}
		return err
	}

	unlockKey, err := l.keyed.lock(waitCtx, userID)
	if err != nil {
		return busy(err)
	}
	defer unlockKey()

	select {
	case l.sem <- struct{}{}:
		defer func() { <-l.sem }()
	case <-waitCtx.Done():
		return busy(waitCtx.Err())
	}

	if l.locker != nil {
		release, err := l.acquireAdvisory(waitCtx, userID)
		if err != nil {
			return busy(err)
		}
		defer func() { _ = release() }()
	}

	return fn(ctx)
}

func (l *userOAuthLocker) acquireAdvisory(ctx context.Context, userID string) (func() error, error) {
	objID := store.StableProjectHash(userID)
	backoff := l.minBack
	for {
		acquired, release, err := l.locker.TryAdvisoryLockObject(ctx, store.LockGitHubUserOAuth, objID)
		if err != nil {
			if release != nil {
				_ = release()
			}
			return nil, err
		}
		if acquired {
			return release, nil
		}
		_ = release()

		sleep := backoff/2 + rand.N(backoff/2+1)
		t := time.NewTimer(sleep)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		if backoff *= 2; backoff > l.maxBack {
			backoff = l.maxBack
		}
	}
}

// keyedMutex is a context-aware per-key mutex whose entries are freed when no
// goroutine holds or awaits them.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedMutexEntry
}

type keyedMutexEntry struct {
	ch   chan struct{}
	refs int
}

func (k *keyedMutex) lock(ctx context.Context, key string) (func(), error) {
	k.mu.Lock()
	e := k.m[key]
	if e == nil {
		e = &keyedMutexEntry{ch: make(chan struct{}, 1)}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()

	drop := func() {
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.ch <- struct{}{}:
		return func() { <-e.ch; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}
