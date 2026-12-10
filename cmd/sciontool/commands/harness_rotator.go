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
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

const (
	harnessRotationPollInterval = 2 * time.Second
	harnessRotationMaxWait      = 5 * time.Minute
)

// harnessRotator implements hub.HarnessRotator. It restarts only the harness
// process in its existing tmux pane, allowing the wrapper to read the fresh
// token file and continue the current conversation.
type harnessRotator struct {
	uid, gid   int
	tmux       tmuxRunFunc
	resumeCmd  string
	staticEnv  map[string]string
	isIdle     func() bool
	resetReady func() (string, error)
	// prepareRespawn runs before the pane is respawned, so the replacement's
	// session-start hook sees a promptless launch. Skipped when the harness
	// was still busy at the wait limit, to keep real work's activity.
	prepareRespawn func()
	// afterRespawn runs once the pane is respawned, with the replacement's
	// init-run nonce, to watch its readiness.
	afterRespawn     func(nonce string)
	beginRotation    func() error
	endRotation      func() error
	acquireLock      func(context.Context) (func(), error)
	acquireReadyLock func(context.Context) (func(), error)
	pollInterval     time.Duration
	maxWait          time.Duration
}

func newHarnessRotator(uid, gid int, resumeCmd string, envOverlay map[string]string, isIdle func() bool) *harnessRotator {
	staticEnv := make(map[string]string)
	for _, name := range githubTokenEnvVars {
		if value := envOverlay[name]; value != "" {
			staticEnv[name] = value
		}
	}
	return &harnessRotator{
		uid: uid, gid: gid, tmux: runTmuxAsAgent, resumeCmd: resumeCmd,
		staticEnv: staticEnv, isIdle: isIdle, pollInterval: harnessRotationPollInterval,
		maxWait: harnessRotationMaxWait,
	}
}

func (r *harnessRotator) RotateGitHubToken(ctx context.Context) (retErr error) {
	if r.resumeCmd == "" {
		return nil
	}
	timedOut := false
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
				timedOut = true
			case <-timer.C:
				continue
			}
			break
		}
	}
	if r.acquireLock != nil {
		unlock, err := r.acquireLock(ctx)
		if err != nil {
			return fmt.Errorf("acquiring delivery lock: %w", err)
		}
		defer unlock()
		if !timedOut && r.isIdle != nil && !r.isIdle() {
			return fmt.Errorf("harness became busy while waiting for delivery lock")
		}
	}
	if r.acquireReadyLock != nil {
		unlock, err := r.acquireReadyLock(ctx)
		if err != nil {
			return fmt.Errorf("acquiring readiness lock: %w", err)
		}
		defer unlock()
	}
	for _, name := range githubTokenEnvVars {
		for _, scope := range [][]string{{"-g"}, {"-t", harnessSessionName}} {
			args := append([]string{"set-environment"}, scope...)
			if value, ok := r.staticEnv[name]; ok && value != "" {
				args = append(args, name, value)
			} else {
				args = append(args, "-u", name)
			}
			out, err := r.tmux(ctx, r.uid, r.gid, args...)
			if err != nil {
				if isMissingPaneOutput(out) {
					return nil
				}
				return fmt.Errorf("updating %s in tmux environment: %w", name, err)
			}
		}
	}
	if r.beginRotation != nil {
		if err := r.beginRotation(); err != nil {
			return fmt.Errorf("gating harness rotation: %w", err)
		}
		defer func() {
			if err := r.endRotation(); err != nil && retErr == nil {
				retErr = fmt.Errorf("clearing rotation gate: %w", err)
			}
		}()
	}
	out, err := r.tmux(ctx, r.uid, r.gid, "set-option", "-t", harnessSessionName, "@scion_harness_started", fmt.Sprint(time.Now().Unix()))
	if err != nil {
		if isMissingPaneOutput(out) {
			return nil
		}
		return fmt.Errorf("resetting harness launch time: %w", err)
	}
	nonce := ""
	if r.resetReady != nil {
		var err error
		nonce, err = r.resetReady()
		if err != nil {
			return fmt.Errorf("resetting harness readiness: %w", err)
		}
		out, err := r.tmux(ctx, r.uid, r.gid, "set-environment", "-t", harnessSessionName, state.HarnessRunNonceEnv, nonce)
		if err != nil {
			return fmt.Errorf("setting harness run nonce: %w (%s)", err, out)
		}
	}
	// The replacement resumes the conversation without a prompt, whatever
	// the original launch carried.
	for _, scope := range [][]string{{"-g"}, {"-t", harnessSessionName}} {
		args := append(append([]string{"set-environment"}, scope...), "-u", envInitialTask)
		if out, err := r.tmux(ctx, r.uid, r.gid, args...); err != nil {
			if isMissingPaneOutput(out) {
				return nil
			}
			return fmt.Errorf("clearing %s in tmux environment: %w", envInitialTask, err)
		}
	}
	if r.prepareRespawn != nil && !timedOut {
		r.prepareRespawn()
	}
	out, err = r.tmux(ctx, r.uid, r.gid, "respawn-pane", "-k", "-t", harnessPaneTarget, r.resumeCmd)
	if err != nil {
		if isMissingPaneOutput(out) {
			return nil
		}
		return fmt.Errorf("respawning harness pane: %w", err)
	}
	if r.afterRespawn != nil && nonce != "" {
		r.afterRespawn(nonce)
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
func unwrapAgentWindowCommand(childArgs []string) (string, bool) {
	if len(childArgs) < 3 || (childArgs[0] != "sh" && childArgs[0] != "/bin/sh") || childArgs[1] != "-c" {
		return "", false
	}
	for _, prefix := range []string{tmuxAgentWindowShPrefix, tmuxAgentWindowBinShPrefix} {
		i := strings.Index(childArgs[2], prefix)
		if i < 0 {
			continue
		}
		wrapper, _, ok := readSingleQuotedContent(childArgs[2][i+len(prefix):])
		if ok {
			return wrapper, true
		}
	}
	return "", false
}

func stripHarnessWrapper(wrapper string) string {
	if strings.HasPrefix(wrapper, "printf ") {
		if at := strings.Index(wrapper, "; "); at >= 0 {
			wrapper = wrapper[at+2:]
		}
	}
	if at := strings.Index(wrapper, "; scion_hrc=$?"); at >= 0 {
		wrapper = wrapper[:at]
	}
	return strings.TrimSpace(wrapper)
}

const copilotOAuthMarker = "SCION_COPILOT_GITHUB_USER_OAUTH"

func isCopilotOAuthLaunch(childArgs []string, startCommand string) bool {
	wrapper, ok := unwrapAgentWindowCommand(childArgs)
	if !ok && len(childArgs) == 3 && strings.Contains(childArgs[2], `"$SCION_START_CMD"`) {
		wrapper, ok = unwrapAgentWindowCommand([]string{childArgs[0], childArgs[1], startCommand})
	}
	return ok && strings.HasPrefix(wrapper, `if [ "${SCION_COPILOT_GITHUB_USER_OAUTH:-}" = 1 ]`)
}

func provisionedCopilotOAuthReady(overlay map[string]string, tokenPath string) bool {
	if overlay[copilotOAuthMarker] != "1" {
		return false
	}
	data, err := dirfd.ReadFileNoFollow(tokenPath, 4096)
	if err != nil {
		return false
	}
	line := strings.TrimSuffix(string(data), "\n")
	if strings.Contains(line, "\n") {
		return false
	}
	// Match awk's default field separators in the pane guard.
	token, ok := strings.CutPrefix(strings.Trim(line, " \t"), "ghu_")
	if !ok || token == "" {
		return false
	}
	return !strings.ContainsFunc(token, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	})
}

func isNoAuthChildCommand(childArgs []string) bool {
	wrapper, ok := unwrapAgentWindowCommand(childArgs)
	if !ok {
		return false
	}
	wrapper = stripHarnessWrapper(wrapper)
	return wrapper == "exec bash" || strings.HasSuffix(wrapper, "; exec bash")
}

// hasUnquotedShellControl reports shell syntax that makes wrapper a program
// rather than a simple argv. Quoted characters are literal argv data.
func hasUnquotedShellControl(wrapper string) bool {
	var quote byte
	for i := 0; i < len(wrapper); i++ {
		c := wrapper[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(wrapper) {
				i++
			}
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(wrapper) {
				i++
			}
		case '\'', '"':
			quote = c
		case ';', '&', '|', '`':
			return true
		case '$':
			if i+1 < len(wrapper) && wrapper[i+1] == '(' {
				return true
			}
		}
	}
	return false
}

func isShellAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := word[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func extractHarnessCommandLine(childArgs []string) (string, bool) {
	wrapper, ok := unwrapAgentWindowCommand(childArgs)
	if !ok {
		return "", false
	}
	wrapper = stripHarnessWrapper(wrapper)
	words, ok := parseShellWords(wrapper)
	if !ok || len(words) == 0 || hasUnquotedShellControl(wrapper) || isShellAssignment(words[0]) || words[0] == "exec" {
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

// harnessResumeCommand uses only the broker-staged, task-free resume argv.
// captureAuthFallback covers a conditional Copilot launch that stayed in the
// capture-auth shell after init checked provisioning.
func harnessResumeCommand(agentHome string, rawChildArgs []string, captureAuthFallback bool) string {
	if captureAuthFallback || isNoAuthChildCommand(rawChildArgs) {
		return ""
	}
	stagedPath := filepath.Join(agentHome, ".scion", "harness", "inputs", "resume-argv.json")
	if data, err := dirfd.ReadFileNoFollow(stagedPath, 1<<20); err == nil {
		var staged struct {
			Argv []string `json:"argv"`
		}
		if json.Unmarshal(data, &staged) == nil && len(staged.Argv) > 0 {
			quoted := make([]string, len(staged.Argv))
			for i, arg := range staged.Argv {
				quoted[i] = shellQuoteSingle(arg)
			}
			return wrapHarnessResumeCommand(strings.Join(quoted, " "))
		}
	}
	// Without broker-staged task-free argv, replaying the launch command can
	// resubmit a task or interpret a shell program as arguments.
	return ""
}

func wrapHarnessResumeCommand(cmdLine string) string {
	wrapper := "while [ -e " + state.HarnessRotationFile + " ]; do sleep 0.1; done; " + cmdLine + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t " + `"$TMUX_PANE"` + " > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
	return "sh -c " + shellQuoteSingle(wrapper)
}
