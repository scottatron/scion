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
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DispatchAgentGitHubTokenUser selects per-user GitHub App OAuth (ghu_) token
// delivery through the Hub broker. ghs_ installation tokens are never
// delivered to such agents.
const DispatchAgentGitHubTokenUser = "user"

// githubOAuthReservedKeyPrefix is a reserved namespace that no user, project
// or agent secret/env may occupy (like webhook_endpoint.).
const githubOAuthReservedKeyPrefix = "github_oauth."

// isBlockedGitHubUserOAuthKey reports whether key must never be delivered
// from user/project/config storage, nor read back by an agent, when the
// agent's GitHubTokenPreference is "user". It is a superset of
// isBlockedInstallationGitHubEnvKey. It applies to "user" agents only:
// installation agents keep isBlockedInstallationGitHubEnvKey unchanged so a
// stored COPILOT_GITHUB_TOKEN keeps working for them.
func isBlockedGitHubUserOAuthKey(key string) bool {
	if isBlockedInstallationGitHubEnvKey(key) {
		return true
	}
	switch key {
	case "COPILOT_GITHUB_TOKEN",
		"SCION_GITHUB_APP_CLIENT_SECRET",
		"GITHUB_APP_CLIENT_SECRET",
		"GITHUB_CLIENT_SECRET":
		return true
	}
	return strings.HasPrefix(key, githubOAuthReservedKeyPrefix)
}

// usesUserOAuthGitHubToken reports whether agent receives per-user OAuth
// (ghu_) GitHub tokens from the Hub broker.
func usesUserOAuthGitHubToken(agent *store.Agent) bool {
	return agentGitHubTokenPreference(agent) == DispatchAgentGitHubTokenUser
}

// usesClosedGitHubTokenDoors reports whether the agent's GitHub credentials may
// come only from the Hub (installation or per-user OAuth delivery), so every
// stored/user-supplied GitHub token door is closed for it.
func usesClosedGitHubTokenDoors(agent *store.Agent) bool {
	return usesInstallationGitHubToken(agent) || usesUserOAuthGitHubToken(agent)
}

// githubDoors is how an agent's stored/user-supplied GitHub credential doors
// are closed: not at all, for installation-only agents (the installation key
// set), or for "user" OAuth agents (the wider user key set).
type githubDoors uint8

const (
	doorsOpen githubDoors = iota
	doorsInstallation
	doorsUser
)

func githubDoorsFor(agent *store.Agent) githubDoors {
	switch {
	case usesUserOAuthGitHubToken(agent):
		return doorsUser
	case usesInstallationGitHubToken(agent):
		return doorsInstallation
	}
	return doorsOpen
}

func (d githubDoors) closed() bool { return d != doorsOpen }

func (d githubDoors) blocksEnvKey(key string) bool {
	switch d {
	case doorsUser:
		return isBlockedGitHubUserOAuthKey(key)
	case doorsInstallation:
		return isBlockedInstallationGitHubEnvKey(key)
	}
	return false
}

func (d githubDoors) blocksSecret(secretType, name, target string) bool {
	switch d {
	case doorsUser:
		return isBlockedGitHubUserOAuthSecret(secretType, name, target)
	case doorsInstallation:
		return isBlockedInstallationGitHubSecret(secretType, name, target)
	}
	return false
}

func (d githubDoors) withoutBlockedEnvVars(envVars []store.EnvVar) []store.EnvVar {
	if !d.closed() || len(envVars) == 0 {
		return envVars
	}
	out := make([]store.EnvVar, 0, len(envVars))
	for _, ev := range envVars {
		if !d.blocksEnvKey(ev.Key) {
			out = append(out, ev)
		}
	}
	return out
}

func (d githubDoors) withoutBlockedSecrets(metas []secret.SecretMeta) []secret.SecretMeta {
	if !d.closed() || len(metas) == 0 {
		return metas
	}
	out := make([]secret.SecretMeta, 0, len(metas))
	for _, m := range metas {
		if !d.blocksSecret(m.SecretType, m.Name, m.Target) {
			out = append(out, m)
		}
	}
	return out
}

// agentGitHubDoors is the tri-state store-backed form of githubDoorsFor; any
// lookup failure is returned so callers fail closed.
func (s *Server) agentGitHubDoors(ctx context.Context, agentID string) (githubDoors, error) {
	if agentID == "" {
		return doorsOpen, nil
	}
	if s == nil || s.store == nil {
		return doorsOpen, errors.New("store unavailable")
	}
	ag, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return doorsOpen, err
	}
	return githubDoorsFor(ag), nil
}
