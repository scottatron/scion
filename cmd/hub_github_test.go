// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package cmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGitHubOAuthSvc struct {
	statuses []*hubclient.GitHubOAuthStatus
	calls    int
}

func (f *fakeGitHubOAuthSvc) Status(context.Context) (*hubclient.GitHubOAuthStatus, error) {
	i := f.calls
	if i >= len(f.statuses) {
		i = len(f.statuses) - 1
	}
	f.calls++
	return f.statuses[i], nil
}
func (f *fakeGitHubOAuthSvc) Disconnect(context.Context) error { return nil }

func TestHubGitHubConnect_PollsUntilGenerationAdvances(t *testing.T) {
	old := hubGitHubPollInterval
	hubGitHubPollInterval = time.Millisecond
	defer func() { hubGitHubPollInterval = old }()
	var opened string
	hubGitHubOpenBrowser = func(u string) error { opened = u; return nil }

	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{
		{Configured: true, Status: "connected", Connected: true, GitHubLogin: "old", Generation: 3},
		{Configured: true, Status: "connected", Connected: true, GitHubLogin: "old", Generation: 3},
		{Configured: true, Status: "connected", Connected: true, GitHubLogin: "octo", Generation: 4},
	}}
	var out, errw bytes.Buffer
	require.NoError(t, runHubGitHubConnect(context.Background(), svc, "https://hub.example/", &out, &errw, time.Second, true))
	assert.Equal(t, "https://hub.example/api/v1/github-oauth/authorize", opened)
	assert.Contains(t, out.String(), "Connected GitHub account octo")
}

func TestHubGitHubConnect_NotConfigured(t *testing.T) {
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Status: "unconnected"}}}
	var out, errw bytes.Buffer
	require.Error(t, runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, time.Second, false))
}

func TestHubGitHubConnect_ExperimentDisabledFailsFast(t *testing.T) {
	fastGitHubPoll(t)
	opened := false
	hubGitHubOpenBrowser = func(string) error { opened = true; return nil }
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Configured: true, ExperimentDisabled: true, Status: "unconnected"}}}
	var out, errw bytes.Buffer
	err := runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, time.Second, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub.github_user_oauth")
	assert.False(t, opened)
	assert.Equal(t, 1, svc.calls, "no polling after the initial status call")
	assert.NotContains(t, out.String(), "authorize")
}

func TestHubGitHubStatus_Unconnected(t *testing.T) {
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Configured: true, Status: "reauth_required", GitHubLogin: "octo"}}}
	var out bytes.Buffer
	require.NoError(t, runHubGitHubStatus(context.Background(), svc, &out))
	assert.Contains(t, out.String(), "reauth_required")
	assert.Contains(t, out.String(), "scion hub github connect")
}

func TestHubGitHubStatus_NotConfiguredStillShowsGrant(t *testing.T) {
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Status: "revoking", Connected: true, GitHubLogin: "octo"}}}
	var out bytes.Buffer
	require.NoError(t, runHubGitHubStatus(context.Background(), svc, &out))
	assert.Contains(t, out.String(), "not configured")
	assert.Contains(t, out.String(), "revoking")
	assert.Contains(t, out.String(), "octo")
}

// httpStatusSvc builds a real hubclient against an httptest server whose
// status endpoint is driven by handler.
func httpStatusSvc(t *testing.T, handler http.HandlerFunc) hubclient.GitHubOAuthService {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := hubclient.New(srv.URL, hubclient.WithBearerToken("t"), hubclient.WithRetry(0, time.Millisecond))
	require.NoError(t, err)
	return c.GitHubOAuth()
}

func fastGitHubPoll(t *testing.T) {
	old, oldOpen := hubGitHubPollInterval, hubGitHubOpenBrowser
	hubGitHubPollInterval = time.Millisecond
	hubGitHubOpenBrowser = func(string) error { return nil }
	t.Cleanup(func() { hubGitHubPollInterval, hubGitHubOpenBrowser = old, oldOpen })
}

func TestHubGitHubConnect_PollFatalOn4xx(t *testing.T) {
	fastGitHubPoll(t)
	var calls int32
	svc := httpStatusSvc(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1) == 1 {
			_, _ = w.Write([]byte(`{"configured":true,"status":"unconnected"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"session revoked"}}`))
	})
	var out, errw bytes.Buffer
	start := time.Now()
	err := runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, 30*time.Second, false)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "timed out")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.EqualValues(t, 2, atomic.LoadInt32(&calls))
}

func TestHubGitHubConnect_PollRetriesTransient5xx(t *testing.T) {
	fastGitHubPoll(t)
	var calls int32
	svc := httpStatusSvc(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			_, _ = w.Write([]byte(`{"configured":true,"status":"unconnected","generation":1}`))
		case 2:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"code":"bad_gateway","message":"x"}}`))
		default:
			_, _ = w.Write([]byte(`{"configured":true,"status":"connected","connected":true,"github_login":"octo","generation":2}`))
		}
	})
	var out, errw bytes.Buffer
	require.NoError(t, runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, 10*time.Second, false))
	assert.Contains(t, out.String(), "Connected GitHub account octo")
}

func TestHubGitHubConnect_RevokingFailsFast(t *testing.T) {
	opened := false
	fastGitHubPoll(t)
	hubGitHubOpenBrowser = func(string) error { opened = true; return nil }
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Configured: true, Status: "revoking"}}}
	var out, errw bytes.Buffer
	err := runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, time.Second, true)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disconnect")
	assert.False(t, opened)
}

func TestHubGitHubConnect_ReauthRequiredSurfaced(t *testing.T) {
	fastGitHubPoll(t)
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{
		{Configured: true, Status: "connected", Connected: true, GitHubLogin: "octo", Generation: 3},
		{Configured: true, Status: "reauth_required", Generation: 4, StatusReason: "commit_failed"},
	}}
	var out, errw bytes.Buffer
	err := runHubGitHubConnect(context.Background(), svc, "https://hub.example", &out, &errw, 10*time.Second, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "commit_failed")
	assert.Contains(t, out.String(), "Already connected as octo")
}

func TestHubGitHubConnect_FatalHelper(t *testing.T) {
	assert.False(t, isFatalGitHubPollError(errors.New("connection refused")))
}
