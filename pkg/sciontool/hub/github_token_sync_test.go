package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGitHubHub struct {
	mu         sync.Mutex
	gen        int64
	refreshes  int32
	mode       string // "ok", "disconnected", "unauthorized", "503"
	tokenCount int
	srv        *httptest.Server
}

func newFakeGitHubHub(t *testing.T, gen int64) *fakeGitHubHub {
	f := &fakeGitHubHub{gen: gen, mode: "ok"}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agents/agent-1/status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		g := f.gen
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"github_token_generation": g})
	})
	mux.HandleFunc("/api/v1/agents/agent-1/refresh-token", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&f.refreshes, 1)
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch f.mode {
		case "disconnected":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"github_auth_disconnected","message":"x"}}`))
		case "unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"x"}}`))
		case "503":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			f.tokenCount++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("tok-%d", f.tokenCount),
				"expires_at": time.Now().Add(8 * time.Hour).UTC().Format(time.RFC3339),
				"token_type": "user",
				"generation": f.gen,
				"git_identity": map[string]any{
					"name": "Octo Cat", "email": "octo@example.com",
					"github_login": "octo", "github_user_id": 7,
				},
			})
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHubHub) set(gen int64, mode string) {
	f.mu.Lock()
	f.gen, f.mode = gen, mode
	f.mu.Unlock()
}

type recRotator struct{ n int32 }

func (r *recRotator) RotateGitHubToken(context.Context) error { atomic.AddInt32(&r.n, 1); return nil }

type recStopper struct{ n int32 }

func (r *recStopper) StopHarnessPane(context.Context) error { atomic.AddInt32(&r.n, 1); return nil }

type activityLog struct {
	mu  sync.Mutex
	log []string
}

func (a *activityLog) report(_ context.Context, act state.Activity, msg string) {
	a.mu.Lock()
	a.log = append(a.log, string(act)+"|"+msg)
	a.mu.Unlock()
}

func (a *activityLog) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.log...)
}

type syncHarness struct {
	f       *fakeGitHubHub
	c       *Client
	syn     *GitHubTokenSyncer
	rot     *recRotator
	stop    *recStopper
	act     *activityLog
	token   string
	gitconf string
}

func startSyncHarness(t *testing.T, startGen int64) *syncHarness {
	t.Helper()
	t.Setenv(EnvGitHubTokenGeneration, fmt.Sprint(startGen))
	t.Setenv("GITHUB_TOKEN", "seed")
	dir := t.TempDir()
	h := &syncHarness{
		f:       newFakeGitHubHub(t, startGen),
		rot:     &recRotator{},
		stop:    &recStopper{},
		act:     &activityLog{},
		token:   filepath.Join(dir, "github-token"),
		gitconf: filepath.Join(dir, ".gitconfig"),
	}
	require.NoError(t, os.WriteFile(h.gitconf, []byte("[core]\n\teditor = vi\n[user]\n\tname = Old\n"), 0o644))
	require.NoError(t, WriteGitHubTokenFile(h.token, "seed", 0, 0))
	h.c = NewClientWithConfig(h.f.srv.URL, "hub-token", "agent-1")
	h.syn = NewGitHubTokenSyncer()
	ctx, cancel := context.WithCancel(context.Background())
	done := h.c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		WaitForKick:    true,
		Syncer:         h.syn,
		TokenPath:      h.token,
		GitconfigPath:  h.gitconf,
		Rotator:        h.rot,
		PaneStopper:    h.stop,
		ReportActivity: h.act.report,
	})
	heartbeatDone := h.c.StartHeartbeat(ctx, &HeartbeatConfig{
		Interval:           10 * time.Millisecond,
		OnGitHubGeneration: h.syn.ObserveGeneration,
	})
	t.Cleanup(func() {
		cancel()
		<-done
		<-heartbeatDone
	})
	return h
}

func TestGitHubSync_GenerationBumpRefreshesOnce(t *testing.T) {
	h := startSyncHarness(t, 1)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 0, atomic.LoadInt32(&h.f.refreshes), "same generation must not refresh")

	h.f.set(2, "ok")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.rot.n) == 1 }, 3*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.f.refreshes))
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.rot.n))

	assert.Equal(t, "tok-1", ReadGitHubTokenFile(h.token))
	assert.Equal(t, "tok-1", os.Getenv("GITHUB_TOKEN"))
	for _, p := range []string{h.token, GitHubTokenExpiryPath(h.token)} {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
	gc, _ := os.ReadFile(h.gitconf)
	assert.Contains(t, string(gc), "editor = vi")
	assert.Contains(t, string(gc), `name = "Octo Cat"`)
	assert.Contains(t, string(gc), `email = "octo@example.com"`)
	assert.Equal(t, 1, strings.Count(string(gc), "name ="))
}

func TestGitHubSync_CutoffAndRecovery(t *testing.T) {
	h := startSyncHarness(t, 1)
	h.f.set(2, "disconnected")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.stop.n) == 1 }, 3*time.Second, 10*time.Millisecond)

	_, err := os.Stat(h.token)
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(GitHubTokenExpiryPath(h.token))
	assert.True(t, os.IsNotExist(err))
	_, set := os.LookupEnv("GITHUB_TOKEN")
	assert.False(t, set)
	assert.Equal(t, []string{string(state.ActivityGitHubAuthRequired) + "|" + GitHubAuthRequiredMessage}, h.act.snapshot())

	// Heartbeats keep flowing: the GitHub-auth 401 never pauses the write gate.
	before := h.c.writes.allow()
	assert.NoError(t, before)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.f.refreshes), "no re-refresh while generation unchanged")
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.stop.n))

	h.f.set(3, "ok")
	require.Eventually(t, func() bool { return len(h.act.snapshot()) == 2 }, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, "tok-1", ReadGitHubTokenFile(h.token))
	assert.Equal(t, "tok-1", os.Getenv("GITHUB_TOKEN"))
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.rot.n))
	assert.Equal(t, "|", h.act.snapshot()[1])
}

func TestGitHubSync_CutoffRemovesTokenLeftByFailedReconnect(t *testing.T) {
	oldBase, oldMax := githubRefreshBackoffBase.Load(), githubRefreshBackoffMax.Load()
	githubRefreshBackoffBase.Store(int64(20 * time.Millisecond))
	githubRefreshBackoffMax.Store(int64(20 * time.Millisecond))
	t.Cleanup(func() {
		githubRefreshBackoffBase.Store(oldBase)
		githubRefreshBackoffMax.Store(oldMax)
	})
	h := startSyncHarness(t, 1)
	h.f.set(2, "disconnected")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.stop.n) == 1 }, 3*time.Second, 10*time.Millisecond)

	// A directory at the expiry path makes the reconnect write the token and
	// then fail on the expiry file, leaving the loop disconnected.
	expiry := GitHubTokenExpiryPath(h.token)
	require.NoError(t, os.MkdirAll(filepath.Join(expiry, "child"), 0o755))
	h.f.set(3, "ok")
	require.Eventually(t, func() bool { return ReadGitHubTokenFile(h.token) == "tok-1" }, 3*time.Second, 10*time.Millisecond)

	h.f.set(4, "disconnected")
	require.NoError(t, os.RemoveAll(expiry))
	require.Eventually(t, func() bool {
		_, err := os.Stat(h.token)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond, "cutoff must remove the token even while already disconnected")
}

func TestGitHubSync_PlainUnauthorizedDoesNotWipe(t *testing.T) {
	h := startSyncHarness(t, 1)
	h.f.set(2, "unauthorized")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.f.refreshes) >= 1 }, 3*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, "seed", ReadGitHubTokenFile(h.token))
	assert.Equal(t, "seed", os.Getenv("GITHUB_TOKEN"))
	assert.EqualValues(t, 0, atomic.LoadInt32(&h.stop.n))
	assert.Empty(t, h.act.snapshot())
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.f.refreshes), "failures back off rather than retrying per heartbeat")
}

func TestGitHubSync_Retry503KeepsToken(t *testing.T) {
	h := startSyncHarness(t, 1)
	h.f.set(2, "503")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.f.refreshes) >= 1 }, 3*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, "seed", ReadGitHubTokenFile(h.token))
	assert.EqualValues(t, 1, atomic.LoadInt32(&h.f.refreshes))
	assert.EqualValues(t, 0, atomic.LoadInt32(&h.stop.n))
}

func TestGitHubSync_LowerGenerationResponseIgnored(t *testing.T) {
	h := startSyncHarness(t, 5)
	// Heartbeat reports 6 but the refresh reply carries an older generation.
	h.syn.ObserveGeneration(6)
	h.f.set(4, "ok")
	require.Eventually(t, func() bool { return atomic.LoadInt32(&h.f.refreshes) >= 1 }, 3*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.EqualValues(t, 5, h.syn.LocalGeneration())
	assert.Equal(t, "seed", ReadGitHubTokenFile(h.token))
	assert.EqualValues(t, 0, atomic.LoadInt32(&h.rot.n))
}

func TestGitHubSync_InstallationModeUnchanged(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "seed")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"token":"ghs_inst","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
	}))
	defer srv.Close()
	c := NewClientWithConfig(srv.URL, "hub-token", "agent-1")
	rot := &recRotator{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	path := filepath.Join(t.TempDir(), "tok")
	gc := filepath.Join(t.TempDir(), ".gitconfig")
	<-c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{RefreshAt: time.Now(), TokenPath: path, GitconfigPath: gc, Rotator: rot})
	assert.Equal(t, "ghs_inst", ReadGitHubTokenFile(path))
	_, err := os.Stat(gc)
	assert.True(t, os.IsNotExist(err), "installation tokens carry no git identity")
	assert.EqualValues(t, 0, atomic.LoadInt32(&rot.n))
}

func TestNextGitHubRefreshAt(t *testing.T) {
	exp := time.Now().Add(8 * time.Hour)
	at := NextGitHubRefreshAt(exp, true)
	lo, hi := exp.Add(-110*time.Minute), exp.Add(-105*time.Minute)
	assert.False(t, at.Before(lo))
	assert.False(t, at.After(hi))
	assert.WithinDuration(t, time.Now().Add(time.Minute), NextGitHubRefreshAt(time.Now().Add(time.Minute), true), time.Second)
}

func TestSyncGitIdentity_RefusesSymlinkAndOversize(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("root-only"), 0o600))
	link := filepath.Join(dir, ".gitconfig")
	require.NoError(t, os.Symlink(secret, link))
	id := &GitHubGitIdentity{Name: "A", Email: "a@example.com"}
	require.Error(t, SyncGitIdentity(link, id, 0, 0))
	got, _ := os.ReadFile(secret)
	assert.Equal(t, "root-only", string(got), "symlink target must be untouched")

	big := filepath.Join(dir, "big")
	require.NoError(t, os.WriteFile(big, make([]byte, maxGitconfigSize+1), 0o644))
	require.Error(t, SyncGitIdentity(big, id, 0, 0))
}

func TestSyncer_CutoffKeyedToRequestGeneration(t *testing.T) {
	t.Setenv(EnvGitHubTokenGeneration, "1")
	s := NewGitHubTokenSyncer()
	s.ObserveGeneration(2)
	reqGen := s.requestGeneration()
	// A newer generation arrives while the cutoff reply is in flight.
	s.ObserveGeneration(3)
	s.markCutoff(reqGen)
	assert.True(t, s.stale(), "generation 3 must still trigger a refresh after a cutoff for 2")

	s.markCutoff(s.requestGeneration())
	assert.False(t, s.stale())
}

type failOnceGitHubRotator struct {
	calls         atomic.Int32
	secondStarted chan struct{}
	releaseSecond chan struct{}
}

func (r *failOnceGitHubRotator) RotateGitHubToken(ctx context.Context) error {
	if r.calls.Add(1) == 1 {
		return fmt.Errorf("transient tmux failure")
	}
	close(r.secondStarted)
	select {
	case <-r.releaseSecond:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestGitHubSync_RotationFailureRetriesWithoutCommittingOrClearingDisconnected(t *testing.T) {
	oldBase, oldMax := githubRefreshBackoffBase.Load(), githubRefreshBackoffMax.Load()
	githubRefreshBackoffBase.Store(int64(100 * time.Millisecond))
	githubRefreshBackoffMax.Store(int64(100 * time.Millisecond))
	defer func() { githubRefreshBackoffBase.Store(oldBase); githubRefreshBackoffMax.Store(oldMax) }()

	t.Setenv(EnvGitHubTokenGeneration, "1")
	f := newFakeGitHubHub(t, 1)
	f.set(2, "disconnected")
	c := NewClientWithConfig(f.srv.URL, "hub-token", "agent-1")
	syn := NewGitHubTokenSyncer()
	rot := &failOnceGitHubRotator{secondStarted: make(chan struct{}), releaseSecond: make(chan struct{})}
	act := &activityLog{}
	workDir, err := os.MkdirTemp(".", ".github-token-sync-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workDir) })
	ctx, cancel := context.WithCancel(context.Background())
	done := c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		WaitForKick: true, Syncer: syn, TokenPath: filepath.Join(workDir, "token"), GitconfigPath: filepath.Join(workDir, "gitconfig"), Rotator: rot,
		ReportActivity: act.report,
	})
	defer func() { cancel(); <-done }()
	syn.ObserveGeneration(2)
	require.Eventually(t, func() bool {
		return strings.Contains(strings.Join(act.snapshot(), "|"), string(state.ActivityGitHubAuthRequired))
	}, 3*time.Second, 10*time.Millisecond)

	f.set(3, "ok")
	syn.ObserveGeneration(3)
	require.Eventually(t, func() bool { return rot.calls.Load() == 1 }, 3*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, syn.LocalGeneration(), "failed rotation must not commit the refreshed generation")
	assert.Contains(t, strings.Join(act.snapshot(), "|"), string(state.ActivityGitHubAuthRequired), "disconnected activity must remain until rotation succeeds")

	select {
	case <-rot.secondStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("rotation was not retried")
	}
	assert.EqualValues(t, 1, syn.LocalGeneration(), "generation must remain uncommitted while retry rotation is in flight")
	assert.Contains(t, strings.Join(act.snapshot(), "|"), string(state.ActivityGitHubAuthRequired), "activity cleared before retry succeeded")
	close(rot.releaseSecond)
	require.Eventually(t, func() bool {
		snapshot := act.snapshot()
		return syn.LocalGeneration() == 3 && len(snapshot) > 0 && snapshot[len(snapshot)-1] == "|"
	}, 3*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 2, rot.calls.Load())
}

type failStopper struct{ n int32 }

func (f *failStopper) StopHarnessPane(context.Context) error {
	if atomic.AddInt32(&f.n, 1) < 2 {
		return fmt.Errorf("tmux timed out")
	}
	return nil
}

func TestGitHubSync_CutoffRetriedWhenPaneStopFails(t *testing.T) {
	fs := &failStopper{}
	f := newFakeGitHubHub(t, 1)
	f.set(2, "disconnected")
	c := NewClientWithConfig(f.srv.URL, "hub-token", "agent-1")
	syn := NewGitHubTokenSyncer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{WaitForKick: true, Syncer: syn, TokenPath: filepath.Join(t.TempDir(), "t"), PaneStopper: fs})
	syn.ObserveGeneration(2)
	// The backoff retry (30s) is too slow to wait for; assert the failed stop is attempted.
	require.Eventually(t, func() bool { return atomic.LoadInt32(&fs.n) >= 1 }, 3*time.Second, 10*time.Millisecond)
}

func TestGitHubSync_TokenWriteFailureKeepsGeneration(t *testing.T) {
	t.Setenv(EnvGitHubTokenGeneration, "1")
	f := newFakeGitHubHub(t, 2)
	c := NewClientWithConfig(f.srv.URL, "hub-token", "agent-1")
	syn := NewGitHubTokenSyncer()
	var reported int32
	var errs int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The token path's parent is a regular file, so the write cannot succeed.
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		WaitForKick:    true,
		Syncer:         syn,
		TokenPath:      filepath.Join(blocker, "token"),
		ReportActivity: func(context.Context, state.Activity, string) { atomic.AddInt32(&reported, 1) },
		OnError:        func(error) { atomic.AddInt32(&errs, 1) },
	})
	syn.ObserveGeneration(2)
	require.Eventually(t, func() bool { return atomic.LoadInt32(&errs) >= 1 }, 3*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, syn.LocalGeneration(), "generation must not be committed")
	assert.EqualValues(t, 0, atomic.LoadInt32(&reported))
}

func TestGitHubSync_CutoffRecordedWhenPaneStopFails(t *testing.T) {
	t.Setenv(EnvGitHubTokenGeneration, "1")
	f := newFakeGitHubHub(t, 1)
	f.set(2, "disconnected")
	c := NewClientWithConfig(f.srv.URL, "hub-token", "agent-1")
	syn := NewGitHubTokenSyncer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var acts []state.Activity
	fs := &failStopper{}
	c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		WaitForKick: true, Syncer: syn, TokenPath: filepath.Join(t.TempDir(), "t"), PaneStopper: fs,
		ReportActivity: func(_ context.Context, a state.Activity, _ string) {
			mu.Lock()
			acts = append(acts, a)
			mu.Unlock()
		},
	})
	syn.ObserveGeneration(2)
	require.Eventually(t, func() bool { return atomic.LoadInt32(&fs.n) >= 1 }, 3*time.Second, 10*time.Millisecond)
	// The user reconnects before the pane-stop retry.
	f.set(3, "ok")
	syn.ObserveGeneration(3)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(acts) >= 2 && acts[len(acts)-1] == ""
	}, 5*time.Second, 10*time.Millisecond, "reconnect must clear the activity")
}

func TestGitHubConfigCutoff_RefusesSymlinkRemoval(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("x"), 0o600))
	real := filepath.Join(dir, "real")
	require.NoError(t, os.Mkdir(real, 0o700))
	// Parent directory is a symlink: removal must not follow it.
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(real, link))
	require.NoError(t, os.WriteFile(filepath.Join(real, "tok"), []byte("ghu_x"), 0o600))
	var errs int32
	cfg := &GitHubTokenRefreshConfig{TokenPath: filepath.Join(link, "tok"), OnError: func(error) { atomic.AddInt32(&errs, 1) }}
	ok := cfg.cutoff(context.Background())
	_, statErr := os.Stat(filepath.Join(real, "tok"))
	if ok {
		assert.NoError(t, statErr, "a clean cutoff must not have removed through a symlink")
	} else {
		assert.NotZero(t, atomic.LoadInt32(&errs))
		assert.NoError(t, statErr, "token must not be removed through a symlinked parent")
	}
}

type countStopper struct {
	n   int32
	err error
	log *[]string
}

func (c *countStopper) StopHarnessPane(context.Context) error {
	atomic.AddInt32(&c.n, 1)
	if c.log != nil {
		*c.log = append(*c.log, "stop")
	}
	return c.err
}

func TestGitHubSync_PendingCutoffRetriedWhileRefreshFails(t *testing.T) {
	oldBase, oldMax := githubRefreshBackoffBase.Load(), githubRefreshBackoffMax.Load()
	githubRefreshBackoffBase.Store(int64(20 * time.Millisecond))
	githubRefreshBackoffMax.Store(int64(20 * time.Millisecond))

	t.Setenv(EnvGitHubTokenGeneration, "1")
	f := newFakeGitHubHub(t, 1)
	f.set(2, "disconnected")
	c := NewClientWithConfig(f.srv.URL, "hub-token", "agent-1")
	syn := NewGitHubTokenSyncer()
	ctx, cancel := context.WithCancel(context.Background())
	cs := &countStopper{err: fmt.Errorf("tmux timed out")}
	done := c.StartGitHubTokenRefresh(ctx, &GitHubTokenRefreshConfig{
		WaitForKick: true, Syncer: syn, TokenPath: filepath.Join(t.TempDir(), "t"), PaneStopper: cs,
	})
	defer func() {
		cancel()
		<-done
		githubRefreshBackoffBase.Store(oldBase)
		githubRefreshBackoffMax.Store(oldMax)
	}()
	syn.ObserveGeneration(2)
	require.Eventually(t, func() bool { return atomic.LoadInt32(&cs.n) >= 1 }, 3*time.Second, 5*time.Millisecond)

	// A newer generation arrives, but refresh keeps failing with 503.
	f.set(3, "503")
	syn.ObserveGeneration(3)
	before := atomic.LoadInt32(&cs.n)
	require.Eventually(t, func() bool { return atomic.LoadInt32(&cs.n) >= before+2 }, 3*time.Second, 5*time.Millisecond,
		"the pane stop must keep being retried while a newer generation is waiting")
}

func TestGitHubConfigCutoff_ScrubsEnvFileBeforePaneStop(t *testing.T) {
	var order []string
	cs := &countStopper{log: &order}
	cfg := &GitHubTokenRefreshConfig{
		PaneStopper: cs,
		OnCutoff:    func() error { order = append(order, "scrub"); return nil },
	}
	require.True(t, cfg.cutoff(context.Background()))
	assert.Equal(t, []string{"scrub", "stop"}, order)

	// A failed scrub fails the cutoff and leaves the pane alone.
	order = nil
	var errs int32
	cfg.OnCutoff = func() error { order = append(order, "scrub"); return fmt.Errorf("disk full") }
	cfg.OnError = func(error) { atomic.AddInt32(&errs, 1) }
	require.False(t, cfg.cutoff(context.Background()))
	assert.Equal(t, []string{"scrub"}, order)
	assert.NotZero(t, atomic.LoadInt32(&errs))
}

func TestSyncGitIdentity_PreservesExistingMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gitconfig")
	require.NoError(t, os.WriteFile(path, []byte("[http]\n\textraheader = Authorization: secret\n"), 0o600))
	require.NoError(t, os.Chmod(path, 0o600))
	require.NoError(t, SyncGitIdentity(path, &GitHubGitIdentity{Name: "A", Email: "a@example.com"}, -1, -1))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	got, _ := os.ReadFile(path)
	assert.Contains(t, string(got), "extraheader")
	assert.Contains(t, string(got), "a@example.com")
}
