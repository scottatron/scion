package hub

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

const (
	// EnvGitHubTokenGeneration seeds the agent's local per-user GitHub token
	// generation.
	EnvGitHubTokenGeneration = "SCION_GITHUB_TOKEN_GENERATION"

	// GitHubTokenTypeUser marks a refresh reply carrying a per-user OAuth token.
	GitHubTokenTypeUser = "user"

	// GitHubAuthRequiredMessage is the status message shown while the agent's
	// GitHub access is cut off.
	GitHubAuthRequiredMessage = state.GitHubAuthRequiredMessage

	// userTokenRefreshLead is how long before expiry an 8h user token is
	// refreshed; jitter is added on top of it so agents do not refresh in step.
	userTokenRefreshLead   = 110 * time.Minute
	userTokenRefreshJitter = 5 * time.Minute

	maxGitconfigSize = 1 << 20
)

// Atomic so tests can shorten the retry backoff while loops from earlier
// tests are still winding down.
var githubRefreshBackoffBase, githubRefreshBackoffMax atomic.Int64

func init() {
	githubRefreshBackoffBase.Store(int64(30 * time.Second))
	githubRefreshBackoffMax.Store(int64(5 * time.Minute))
}

// HarnessRotator restarts the harness so it picks up a rotated GitHub token.
// The default is a no-op; the harness wrapper implements the respawn.
type HarnessRotator interface {
	RotateGitHubToken(ctx context.Context) error
}

// PaneStopper stops the active harness pane when GitHub access is cut off.
type PaneStopper interface {
	StopHarnessPane(ctx context.Context) error
}

// ActivityReporter reports the agent's activity and message. An empty
// activity clears a previously reported github_auth_required activity.
type ActivityReporter func(ctx context.Context, activity state.Activity, message string)

// GitHubTokenSyncer tracks the agent's local GitHub token generation and
// turns observed generation bumps into refreshes.
type GitHubTokenSyncer struct {
	mu       sync.Mutex
	local    int64
	observed int64
	// cutoffGen is the observed generation a cutoff was already applied for;
	// it keeps the same generation from refreshing again until it advances.
	cutoffGen int64
	kick      chan struct{}
}

// NewGitHubTokenSyncer returns a syncer whose local generation is seeded from
// SCION_GITHUB_TOKEN_GENERATION.
func NewGitHubTokenSyncer() *GitHubTokenSyncer {
	s := &GitHubTokenSyncer{kick: make(chan struct{}, 1)}
	if v, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(EnvGitHubTokenGeneration)), 10, 64); err == nil {
		s.local, s.observed = v, v
	}
	return s
}

// LocalGeneration returns the generation of the token currently delivered.
func (s *GitHubTokenSyncer) LocalGeneration() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.local
}

// ObserveGeneration records a generation reported by a heartbeat reply. A
// generation above the local one triggers a single refresh; concurrent
// triggers coalesce.
func (s *GitHubTokenSyncer) ObserveGeneration(gen int64) {
	s.mu.Lock()
	if gen > s.observed {
		s.observed = gen
	}
	need := s.observed > s.local && s.observed > s.cutoffGen
	s.mu.Unlock()
	if need {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
}

func (s *GitHubTokenSyncer) stale() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observed > s.local && s.observed > s.cutoffGen
}

// requestGeneration is the observed generation at the moment a refresh is
// issued: the generation that request answers for.
func (s *GitHubTokenSyncer) requestGeneration() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.observed
}

// markCutoff records that a cutoff was applied for the request issued at
// reqGen. It is keyed to that generation, not the current observed one, so a
// newer generation seen while the request was in flight still triggers a
// refresh.
func (s *GitHubTokenSyncer) markCutoff(reqGen int64) {
	s.mu.Lock()
	if reqGen > s.cutoffGen {
		s.cutoffGen = reqGen
	}
	s.mu.Unlock()
}

// check reports whether a reply at gen may be used (not lower than the local
// generation) and whether it advances the local generation. It commits
// nothing: call commit once the token has actually been delivered.
func (s *GitHubTokenSyncer) check(gen int64) (use, advanced bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen < s.local {
		return false, false
	}
	return true, gen > s.local
}

// commit records gen as the delivered generation.
func (s *GitHubTokenSyncer) commit(gen int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.local = gen
	if gen > s.observed {
		s.observed = gen
	}
}

// NextGitHubRefreshAt returns when a token expiring at expiry should next be
// refreshed. User tokens refresh 110m before expiry plus up to 5m of jitter,
// floored at now+1m; installation tokens refresh 10m before expiry.
func NextGitHubRefreshAt(expiry time.Time, userToken bool) time.Time {
	now := time.Now()
	var at time.Time
	if userToken {
		at = expiry.Add(-userTokenRefreshLead).Add(time.Duration(rand.Int63n(int64(userTokenRefreshJitter))))
	} else {
		at = expiry.Add(-10 * time.Minute)
	}
	if at.Before(now.Add(time.Minute)) {
		at = now.Add(time.Minute)
	}
	return at
}

func githubRefreshBackoff(fails int, retryAfter time.Duration) time.Duration {
	maxD := time.Duration(githubRefreshBackoffMax.Load())
	d := time.Duration(githubRefreshBackoffBase.Load())
	for i := 1; i < fails && d < maxD; i++ {
		d *= 2
	}
	if d > maxD {
		d = maxD
	}
	if retryAfter > d {
		d = retryAfter
	}
	return d
}

// SyncGitIdentity sets user.name and user.email in the [user] section of the
// git config at path, preserving the rest of the file, via an atomic write.
func SyncGitIdentity(path string, id *GitHubGitIdentity, uid, gid int) error {
	if id == nil || (id.Name == "" && id.Email == "") {
		return nil
	}
	// init runs this as root against a file the agent owns: never follow a
	// symlink, refuse non-regular files and bound the read.
	existing, err := dirfd.ReadFileNoFollow(path, maxGitconfigSize)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out := setGitUserSection(string(existing), id.Name, id.Email)
	if out == string(existing) {
		return nil
	}
	// Never broaden an existing config's mode: it may hold credentials
	// (e.g. http.extraheader) that were protected with 0600.
	mode := os.FileMode(0644)
	if fi, statErr := os.Lstat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}
	return WriteFileNoFollowChown(path, []byte(out), mode, uid, gid)
}

func gitConfigValue(s string) string {
	s = strings.NewReplacer("\n", " ", "\r", " ").Replace(s)
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func setGitUserSection(content, name, email string) string {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if content == "" {
		lines = nil
	}
	isHeader := func(l string) bool {
		t := strings.TrimSpace(l)
		return strings.HasPrefix(t, "[") && strings.Contains(t, "]")
	}
	isUser := func(l string) bool {
		t := strings.ToLower(strings.TrimSpace(l))
		return strings.HasPrefix(t, "[user]")
	}
	keyOf := func(l string) string {
		t := strings.TrimSpace(l)
		if i := strings.IndexAny(t, " \t="); i > 0 {
			return strings.ToLower(t[:i])
		}
		return strings.ToLower(t)
	}
	want := map[string]string{}
	if name != "" {
		want["name"] = name
	}
	if email != "" {
		want["email"] = email
	}

	var out []string
	inUser, seenUser := false, false
	done := map[string]bool{}
	flush := func() {
		for _, k := range []string{"name", "email"} {
			if v, ok := want[k]; ok && !done[k] {
				out = append(out, "\t"+k+" = "+gitConfigValue(v))
				done[k] = true
			}
		}
	}
	for _, l := range lines {
		if isHeader(l) {
			if inUser {
				flush()
			}
			inUser = isUser(l)
			if inUser {
				seenUser = true
			}
			out = append(out, l)
			continue
		}
		if inUser {
			k := keyOf(l)
			if v, ok := want[k]; ok && (k == "name" || k == "email") {
				if !done[k] {
					out = append(out, "\t"+k+" = "+gitConfigValue(v))
					done[k] = true
				}
				continue
			}
		}
		out = append(out, l)
	}
	if inUser {
		flush()
	}
	if !seenUser {
		out = append(out, "[user]")
		flush()
	}
	return strings.Join(out, "\n") + "\n"
}

// defaultGitconfigPath is $HOME/.gitconfig, "" when HOME is unset.
func defaultGitconfigPath() string {
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".gitconfig")
	}
	return ""
}

// runGitHubTokenRefresh is the refresh loop shared by installation and user tokens.
func (c *Client) runGitHubTokenRefresh(ctx context.Context, config *GitHubTokenRefreshConfig, s *GitHubTokenSyncer, timeout time.Duration) {
	var timerC <-chan time.Time
	var timer *time.Timer
	arm := func(at time.Time) {
		if timer != nil {
			timer.Stop()
		}
		d := time.Until(at)
		if d < 0 {
			d = 0
		}
		timer = time.NewTimer(d)
		timerC = timer.C
	}
	disarm := func() {
		if timer != nil {
			timer.Stop()
		}
		timerC = nil
	}
	defer disarm()

	if config.WaitForKick {
		if s.stale() {
			arm(time.Now())
		}
	} else {
		arm(config.RefreshAt)
	}

	fails := 0
	disconnected := false
	// pendingCutoff is set when the credential cutoff was recorded but the
	// pane stop or file removal failed and must be retried.
	pendingCutoff := false
	for {
		fromTimer := false
		select {
		case <-ctx.Done():
			return
		case <-timerC:
			timerC = nil
			fromTimer = true
		case <-s.kick:
			// During error backoff the armed timer decides when to retry, except
			// that a reconnect always preempts a pending cutoff retry.
			if !s.stale() || (fails > 0 && !pendingCutoff) {
				continue
			}
			disarm()
		}

		if fromTimer && pendingCutoff {
			// Retry the failed part of the cutoff on every backoff tick, even
			// when a newer generation is waiting: a refresh that keeps failing
			// must not leave the harness running. A successful refresh below
			// can still recover.
			if config.cutoff(ctx) {
				pendingCutoff = false
				fails = 0
			} else if !s.stale() {
				fails++
				arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
				continue
			}
		}

		reqGen := s.requestGeneration()
		refreshCtx, cancel := context.WithTimeout(ctx, timeout)
		res, err := c.RefreshGitHubTokenFull(refreshCtx)
		cancel()

		if err != nil {
			var re *GitHubRefreshError
			if errors.As(err, &re) && re.IsCutoff() {
				s.markCutoff(reqGen)
				if !disconnected {
					// Record the cutoff even if the pane stop fails, so a
					// reconnect before the retry still clears the activity.
					disconnected = true
					if !config.cutoff(ctx) {
						pendingCutoff = true
						fails++
						arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
						continue
					}
				} else if pendingCutoff {
					fails++
					arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
					continue
				} else if !config.removeCredentials() {
					// A reconnect whose apply failed midway may have left a
					// token on disk while disconnected stayed true.
					pendingCutoff = true
					fails++
					arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
					continue
				}
				fails = 0
				// Nothing to retry until a heartbeat shows a newer generation.
				disarm()
				if s.stale() {
					arm(time.Now())
				}
				continue
			}
			if config.OnError != nil {
				config.OnError(err)
			}
			fails++
			var ra time.Duration
			// A pending cutoff retry must not wait out the Hub's Retry-After.
			if re != nil && !pendingCutoff {
				ra = re.RetryAfter
			}
			arm(time.Now().Add(githubRefreshBackoff(fails, ra)))
			continue
		}

		use, advanced := s.check(res.Generation)
		if !use {
			// A refresh that raced a newer generation: keep what we have.
			fails++
			arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
			continue
		}
		if err := config.apply(ctx, res, advanced || disconnected); err != nil {
			// Nothing was delivered: keep the old generation and activity.
			config.onError(err)
			fails++
			arm(time.Now().Add(githubRefreshBackoff(fails, 0)))
			continue
		}
		s.commit(res.Generation)
		fails = 0
		wasDisconnected := disconnected
		disconnected = false
		pendingCutoff = false
		if wasDisconnected && config.ReportActivity != nil {
			config.ReportActivity(ctx, "", "")
		}
		if config.OnRefreshed != nil {
			config.OnRefreshed(res.Token, res.ExpiresAt)
		}

		if s.stale() {
			arm(time.Now())
			continue
		}
		arm(NextGitHubRefreshAt(res.ExpiresAt, res.TokenType == GitHubTokenTypeUser))
	}
}

// apply delivers a fresh token: files, in-process env, git identity and, when
// rotate is set, the harness rotation hook.
// A failure to write the token or expiry file is returned and nothing else
// is applied.
func (config *GitHubTokenRefreshConfig) apply(ctx context.Context, res *GitHubTokenRefreshResult, rotate bool) error {
	if config.TokenPath != "" {
		if err := WriteGitHubTokenFile(config.TokenPath, res.Token, config.ChownUID, config.ChownGID); err != nil {
			return fmt.Errorf("failed to write GitHub token file: %w", err)
		}
		if err := WriteGitHubTokenExpiry(config.TokenPath, res.ExpiresAt, config.ChownUID, config.ChownGID); err != nil {
			return fmt.Errorf("failed to write GitHub token expiry file: %w", err)
		}
	}
	if err := os.Setenv("GITHUB_TOKEN", res.Token); err != nil {
		config.onError(fmt.Errorf("failed to set GITHUB_TOKEN: %w", err))
	}

	if res.GitIdentity != nil {
		path := config.GitconfigPath
		if path == "" {
			path = defaultGitconfigPath()
		}
		if path != "" {
			if err := SyncGitIdentity(path, res.GitIdentity, config.ChownUID, config.ChownGID); err != nil {
				config.onError(fmt.Errorf("failed to sync git identity: %w", err))
			}
		}
	}
	if rotate && config.Rotator != nil {
		if err := config.Rotator.RotateGitHubToken(ctx); err != nil {
			config.onError(fmt.Errorf("harness rotation failed: %w", err))
		}
	}
	return nil
}

// cutoff removes the delivered token, stops the harness pane and reports
// github_auth_required. It returns false when the pane could not be stopped,
// so the caller retries.
func (config *GitHubTokenRefreshConfig) cutoff(ctx context.Context) bool {
	ok := config.removeCredentials()
	// Scrub the sourced env file before any shell or harness is respawned,
	// or the new shell could reload the old token from it.
	scrubbed := true
	if config.OnCutoff != nil {
		if err := config.OnCutoff(); err != nil {
			config.onError(fmt.Errorf("failed to scrub env file on cutoff: %w", err))
			ok = false
			scrubbed = false
		}
	}
	if config.PaneStopper != nil && scrubbed {
		if err := config.PaneStopper.StopHarnessPane(ctx); err != nil {
			config.onError(fmt.Errorf("failed to stop harness pane: %w", err))
			ok = false
		}
	}
	if config.ReportActivity != nil {
		config.ReportActivity(ctx, state.ActivityGitHubAuthRequired, GitHubAuthRequiredMessage)
	}
	return ok
}

// removeCredentials deletes the token and expiry files and unsets
// GITHUB_TOKEN. It returns false when a file could not be removed.
func (config *GitHubTokenRefreshConfig) removeCredentials() bool {
	ok := true
	if config.TokenPath != "" {
		// Never follow a symlink as root; only a missing file is fine.
		for _, path := range []string{config.TokenPath, GitHubTokenExpiryPath(config.TokenPath)} {
			if _, err := removeFileNoFollow(path); err != nil {
				config.onError(fmt.Errorf("failed to remove %s: %w", path, err))
				ok = false
			}
		}
	}
	_ = os.Unsetenv("GITHUB_TOKEN")
	return ok
}

func (config *GitHubTokenRefreshConfig) onError(err error) {
	if config.OnError != nil {
		config.OnError(err)
	}
}
