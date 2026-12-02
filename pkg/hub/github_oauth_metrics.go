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
	"sort"
	"strings"
	"sync"
)

// Metric names emitted by the GitHub OAuth broker. Labels are drawn from
// small fixed enums only (never user ids, logins or token material).
const (
	MetricGitHubOAuthConnect        = "scion_hub_github_oauth_connect_total"         // result
	MetricGitHubOAuthDisconnect     = "scion_hub_github_oauth_disconnect_total"      // result
	MetricGitHubOAuthRefreshFailure = "scion_hub_github_oauth_refresh_failure_total" // reason
	MetricGitHubOAuthReauthRequired = "scion_hub_github_oauth_reauth_required_total"
	MetricGitHubOAuthRevokeRetry    = "scion_hub_github_oauth_revoke_retry_total" // result
)

// githubOAuthMetrics is a minimal in-process labelled counter set. The Hub
// has no Prometheus registry wired; the counters are served in the JSON
// /metrics response (githubOAuth) and GitHubOAuthMetricsText renders the
// Prometheus exposition format.
type githubOAuthMetrics struct {
	mu       sync.Mutex
	counters map[string]uint64
}

var oauthMetrics = &githubOAuthMetrics{counters: map[string]uint64{}}

func (m *githubOAuthMetrics) inc(name, label string) {
	key := name + "|" + label
	m.mu.Lock()
	m.counters[key]++
	m.mu.Unlock()
}

// Value returns the current counter value (tests, diagnostics).
func (m *githubOAuthMetrics) Value(name, label string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counters[name+"|"+label]
}

// githubOAuthMetricsSnapshot returns counters keyed "name|label" ("name" when
// unlabelled) for the JSON /metrics response; nil when nothing was counted.
func githubOAuthMetricsSnapshot() map[string]uint64 {
	oauthMetrics.mu.Lock()
	defer oauthMetrics.mu.Unlock()
	if len(oauthMetrics.counters) == 0 {
		return nil
	}
	out := make(map[string]uint64, len(oauthMetrics.counters))
	for k, v := range oauthMetrics.counters {
		out[strings.TrimSuffix(k, "|")] = v
	}
	return out
}

// GitHubOAuthMetricsText renders all counters in Prometheus text format.
func GitHubOAuthMetricsText() string {
	oauthMetrics.mu.Lock()
	keys := make([]string, 0, len(oauthMetrics.counters))
	for k := range oauthMetrics.counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		name, label, _ := strings.Cut(k, "|")
		b.WriteString(name)
		if label != "" {
			lname := "result"
			if name == MetricGitHubOAuthRefreshFailure {
				lname = "reason"
			}
			b.WriteString("{" + lname + "=\"" + label + "\"}")
		}
		b.WriteString(" ")
		b.WriteString(uitoa(oauthMetrics.counters[k]))
		b.WriteString("\n")
	}
	oauthMetrics.mu.Unlock()
	return b.String()
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
