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

package commands

import (
	"context"
	"fmt"
	"strings"
)

// githubDisconnectedPlaceholder replaces the harness in the agent window
// while GitHub is disconnected. It keeps the pane (and so the tmux session
// the pane-exited hook watches) alive until the harness is respawned.
const githubDisconnectedPlaceholder = `echo 'GitHub disconnected; reconnect to continue'; while :; do sleep 3600; done`

// tmuxRunFunc runs tmux with args as the agent user and returns its combined
// output.
type tmuxRunFunc func(ctx context.Context, uid, gid int, args ...string) ([]byte, error)

// harnessPaneStopper implements hub.PaneStopper. It respawns the scion:agent
// pane with a placeholder (respawn-pane -k kills the harness inside the
// pane) instead of killing the pane: the pane-exited hook ends the whole
// scion session when the agent window disappears, which would stop the agent
// rather than pause it.
type harnessPaneStopper struct {
	uid, gid int
	tmux     tmuxRunFunc
}

func newHarnessPaneStopper(uid, gid int) *harnessPaneStopper {
	return &harnessPaneStopper{uid: uid, gid: gid, tmux: runTmuxAsAgent}
}

// isMissingPaneOutput reports whether tmux failed because the pane, window,
// session or server does not exist: nothing is left to stop.
func isMissingPaneOutput(out []byte) bool {
	s := string(out)
	for _, m := range []string{"can't find pane", "can't find window", "can't find session", "no server running", "no sessions"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	// A socket error only means "no server" when the socket is absent;
	// "Permission denied" and the like must not be mistaken for it.
	return strings.Contains(s, "error connecting to") &&
		(strings.Contains(s, "No such file or directory") || strings.Contains(s, "Connection refused"))
}

// StopHarnessPane replaces the harness with the placeholder. Only a genuinely
// missing pane or session is success; any other failure (timeout, exec or
// permission error) is returned so the cutoff is retried.
func (s *harnessPaneStopper) StopHarnessPane(ctx context.Context) error {
	// The tmux server inherited the delivered tokens when it started; drop
	// them from its global and session environments so neither the
	// placeholder nor a later pane can inherit them. A failed clear fails the
	// cutoff.
	for _, name := range githubTokenEnvVars {
		for _, scope := range [][]string{{"-g"}, {"-t", harnessSessionName}} {
			args := append(append([]string{"set-environment"}, scope...), "-u", name)
			if out, err := s.tmux(ctx, s.uid, s.gid, args...); err != nil {
				if isMissingPaneOutput(out) {
					return nil
				}
				return fmt.Errorf("clearing %s from tmux environment: %w", name, err)
			}
		}
	}
	out, err := s.tmux(ctx, s.uid, s.gid, "respawn-pane", "-k", "-t", harnessPaneTarget, placeholderCommand())
	if err != nil {
		if isMissingPaneOutput(out) {
			return nil
		}
		return fmt.Errorf("respawning harness pane with placeholder: %w", err)
	}
	// The shell window was started with the launch-time tokens in its
	// environment. Restart it so it gets a fresh shell from the scrubbed tmux
	// environment; this ends any process running in it.
	out, err = s.tmux(ctx, s.uid, s.gid, "respawn-pane", "-k", "-t", shellPaneTarget)
	if err == nil || isMissingPaneOutput(out) {
		return nil
	}
	return fmt.Errorf("respawning shell pane: %w", err)
}

// shellPaneTarget is the interactive shell window created next to the harness.
const shellPaneTarget = "scion:shell"

// harnessSessionName is the tmux session holding the harness window.
const harnessSessionName = "scion"

// githubTokenEnvVars are the delivered token variables to strip.
var githubTokenEnvVars = []string{"GITHUB_TOKEN", "GH_TOKEN", "COPILOT_GITHUB_TOKEN"}

// placeholderCommand runs the placeholder with the token variables unset, in
// case the pane environment still carries them.
func placeholderCommand() string {
	return "exec env -u " + strings.Join(githubTokenEnvVars, " -u ") + " sh -c " + shellQuoteSingle(githubDisconnectedPlaceholder)
}
