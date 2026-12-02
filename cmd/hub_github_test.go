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

func TestHubGitHubStatus_Unconnected(t *testing.T) {
	svc := &fakeGitHubOAuthSvc{statuses: []*hubclient.GitHubOAuthStatus{{Configured: true, Status: "reauth_required", GitHubLogin: "octo"}}}
	var out bytes.Buffer
	require.NoError(t, runHubGitHubStatus(context.Background(), svc, &out))
	assert.Contains(t, out.String(), "reauth_required")
	assert.Contains(t, out.String(), "scion hub github connect")
}
