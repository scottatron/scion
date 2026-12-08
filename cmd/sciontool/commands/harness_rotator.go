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

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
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

// buildHarnessResumeCommand removes the one-shot task and adds the resume
// option exactly once, preserving all other effective launch arguments.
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
	resumeArgs, ok := parseShellWords(resumeFlag)
	if ok && len(resumeArgs) > 0 {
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

// parseShellWords decodes the POSIX single-quoted argv emitted by the runtime.
// It accepts ordinary unquoted/double-quoted words but never evaluates shell.
func parseShellWords(line string) ([]string, bool) {
	var words []string
	for i := 0; i < len(line); {
		for i < len(line) && (line[i] == ' ' || line[i] == 9 || line[i] == 10) {
			i++
		}
		if i == len(line) {
			break
		}
		var word strings.Builder
		for i < len(line) && line[i] != ' ' && line[i] != 9 && line[i] != 10 {
			switch line[i] {
			case 39:
				i++
				closed := false
				for i < len(line) {
					if i+3 < len(line) && line[i] == 39 && line[i+1] == 92 && line[i+2] == 39 && line[i+3] == 39 {
						word.WriteByte(39)
						i += 4
						continue
					}
					if line[i] == 39 {
						i++
						closed = true
						break
					}
					word.WriteByte(line[i])
					i++
				}
				if !closed {
					return nil, false
				}
			case 34:
				i++
				for i < len(line) && line[i] != 34 {
					if line[i] == 92 && i+1 < len(line) {
						i++
					}
					word.WriteByte(line[i])
					i++
				}
				if i == len(line) {
					return nil, false
				}
				i++
			case 92:
				i++
				if i == len(line) {
					return nil, false
				}
				word.WriteByte(line[i])
				i++
			default:
				word.WriteByte(line[i])
				i++
			}
		}
		words = append(words, word.String())
	}
	return words, true
}

// extractHarnessCommandLine unwraps the tmux agent-window shell command and
// returns its effective harness argv line, excluding startup notices and the
// exit/tail recording suffix.
func extractHarnessCommandLine(childArgs []string) (string, bool) {
	if len(childArgs) < 3 || childArgs[0] != "sh" || childArgs[1] != "-c" {
		return "", false
	}
	i := strings.Index(childArgs[2], tmuxAgentWindowShPrefix)
	if i < 0 {
		return "", false
	}
	wrapper, _, ok := readSingleQuotedContent(childArgs[2][i+len(tmuxAgentWindowShPrefix):])
	if !ok {
		return "", false
	}
	if strings.HasPrefix(wrapper, "printf ") {
		if at := strings.Index(wrapper, "; "); at >= 0 {
			wrapper = wrapper[at+2:]
		}
	}
	if at := strings.Index(wrapper, "; scion_hrc=$?"); at >= 0 {
		wrapper = wrapper[:at]
	}
	wrapper = strings.TrimSpace(wrapper)
	words, ok := parseShellWords(wrapper)
	if !ok || len(words) == 0 {
		return "", false
	}
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = shellQuoteSingle(word)
	}
	return strings.Join(quoted, " "), true
}

// readSingleQuotedContent decodes a shell word whose opening quote has already
// been consumed by tmuxAgentWindowShPrefix.
func readSingleQuotedContent(s string) (string, string, bool) {
	var out strings.Builder
	for i := 0; i < len(s); {
		if i+3 < len(s) && s[i] == 39 && s[i+1] == 92 && s[i+2] == 39 && s[i+3] == 39 {
			out.WriteByte(39)
			i += 4
			continue
		}
		if s[i] == 39 {
			return out.String(), s[i+1:], true
		}
		out.WriteByte(s[i])
		i++
	}
	return "", s, false
}

// harnessResumeCommand reads staged config and prefers the effective launch
// argv. Config base is the fallback for runtimes without the tmux wrapper.
func harnessResumeCommand(agentHome string, rawChildArgs []string) string {
	path := filepath.Join(agentHome, ".scion", "harness", "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var cfg struct {
		Command struct {
			Base       []string `yaml:"base"`
			ResumeFlag string   `yaml:"resume_flag"`
			TaskFlag   string   `yaml:"task_flag"`
		} `yaml:"command"`
	}
	if yaml.Unmarshal(data, &cfg) != nil || cfg.Command.ResumeFlag == "" {
		return ""
	}
	cmdArgs := cfg.Command.Base
	if line, ok := extractHarnessCommandLine(rawChildArgs); ok {
		if parsed, valid := parseShellWords(line); valid && len(parsed) > 0 {
			cmdArgs = parsed
		}
	}
	if len(cmdArgs) == 0 {
		return ""
	}
	cmdLine := buildHarnessResumeCommand(cmdArgs, cfg.Command.ResumeFlag, cfg.Command.TaskFlag)
	wrapper := cmdLine + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t " + `"$TMUX_PANE"` + " > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
	return "sh -c " + shellQuoteSingle(wrapper)
}
