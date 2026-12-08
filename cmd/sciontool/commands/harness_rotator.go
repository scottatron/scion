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
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	harnessRotationPollInterval = 2 * time.Second
	harnessRotationMaxWait      = 5 * time.Minute
)

// harnessRotator implements hub.HarnessRotator. It restarts only the harness
// process in its existing tmux pane, allowing the wrapper to read the fresh
// token file and continue the current conversation.
type harnessRotator struct {
	uid, gid     int
	tmux         tmuxRunFunc
	resumeCmd    string
	isIdle       func() bool
	pollInterval time.Duration
	maxWait      time.Duration
}

func newHarnessRotator(uid, gid int, resumeCmd string, isIdle func() bool) *harnessRotator {
	return &harnessRotator{
		uid: uid, gid: gid, tmux: runTmuxAsAgent, resumeCmd: resumeCmd,
		isIdle: isIdle, pollInterval: harnessRotationPollInterval,
		maxWait: harnessRotationMaxWait,
	}
}

func (r *harnessRotator) RotateGitHubToken(ctx context.Context) error {
	if r.resumeCmd == "" {
		return nil
	}
	if r.isIdle != nil {
		interval := r.pollInterval
		if interval <= 0 {
			interval = harnessRotationPollInterval
		}
		waitCtx := ctx
		cancel := func() {}
		if r.maxWait > 0 {
			waitCtx, cancel = context.WithTimeout(ctx, r.maxWait)
		}
		defer cancel()
		for !r.isIdle() {
			timer := time.NewTimer(interval)
			select {
			case <-waitCtx.Done():
				timer.Stop()
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// A busy status must never block token rotation forever.
			case <-timer.C:
				continue
			}
			break
		}
	}
	for _, name := range githubTokenEnvVars {
		for _, scope := range [][]string{{"-g"}, {"-t", harnessSessionName}} {
			args := append(append([]string{"set-environment"}, scope...), "-u", name)
			out, err := r.tmux(ctx, r.uid, r.gid, args...)
			if err != nil {
				if isMissingPaneOutput(out) {
					return nil
				}
				return fmt.Errorf("clearing %s from tmux environment: %w", name, err)
			}
		}
	}
	out, err := r.tmux(ctx, r.uid, r.gid, "respawn-pane", "-k", "-t", harnessPaneTarget, r.resumeCmd)
	if err != nil {
		if isMissingPaneOutput(out) {
			return nil
		}
		return fmt.Errorf("respawning harness pane: %w", err)
	}
	return nil
}

// buildHarnessResumeCommand rebuilds the initial command without its one-shot
// task and adds the harness's resume option exactly once.
func buildHarnessResumeCommand(cmdArgs []string, resumeFlag string, taskFlag string) string {
	args := append([]string(nil), cmdArgs...)
	if taskFlag != "" {
		for i, arg := range args {
			if arg == taskFlag {
				end := i + 1
				if end < len(args) {
					end++
				}
				args = append(args[:i], args[end:]...)
				break
			}
		}
	}
	resumeArgs := strings.Fields(resumeFlag)
	if len(resumeArgs) > 0 {
		found := false
		for i := 0; i+len(resumeArgs) <= len(args); i++ {
			if strings.Join(args[i:i+len(resumeArgs)], "\x00") == strings.Join(resumeArgs, "\x00") {
				found = true
				break
			}
		}
		if !found {
			args = append(args, resumeArgs...)
		}
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuoteSingle(arg)
	}
	return strings.Join(quoted, " ")
}

// harnessResumeCommand reads the staged command configuration and builds the
// command used to resume the harness in its existing tmux pane.
func harnessResumeCommand(agentHome string) string {
	path := filepath.Join(agentHome, ".scion", "harness", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var cfg struct {
		Command struct {
			Base       []string `yaml:"base"`
			ResumeFlag string   `yaml:"resume_flag"`
		} `yaml:"command"`
	}
	if yaml.Unmarshal(data, &cfg) != nil || len(cfg.Command.Base) == 0 || cfg.Command.ResumeFlag == "" {
		return ""
	}
	return buildHarnessResumeCommand(cfg.Command.Base, cfg.Command.ResumeFlag, "")
}
