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
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

func TestHarnessRotator(t *testing.T) {
	t.Run("idle scrubs before respawn", func(t *testing.T) {
		var calls [][]string
		r := &harnessRotator{uid: 10, gid: 20, resumeCmd: "'agent' '--continue'", isIdle: func() bool { return true }}
		r.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			return nil, nil
		}
		if err := r.RotateGitHubToken(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(calls) != len(githubTokenEnvVars)*2+1 {
			t.Fatalf("got %d tmux calls: %v", len(calls), calls)
		}
		for i, c := range calls[:len(calls)-1] {
			if c[0] != "set-environment" || c[len(c)-2] != "-u" || c[len(c)-1] != githubTokenEnvVars[i/2] {
				t.Fatalf("call %d did not clear expected token: %v", i, c)
			}
		}
		last := calls[len(calls)-1]
		if !reflect.DeepEqual(last[:4], []string{"respawn-pane", "-k", "-t", harnessPaneTarget}) || last[4] != r.resumeCmd {
			t.Fatalf("unexpected respawn: %v", last)
		}
	})

	t.Run("preserves static Copilot token while clearing dynamic tokens", func(t *testing.T) {
		var calls [][]string
		r := newHarnessRotator(10, 20, "'agent' '--continue'", map[string]string{"COPILOT_GITHUB_TOKEN": "static-token", "GITHUB_TOKEN": ""}, func() bool { return true })
		r.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			return nil, nil
		}
		if err := r.RotateGitHubToken(context.Background()); err != nil {
			t.Fatal(err)
		}
		for idx, name := range githubTokenEnvVars {
			for scopeIndex := 0; scopeIndex < 2; scopeIndex++ {
				call := calls[idx*2+scopeIndex]
				if name == "COPILOT_GITHUB_TOKEN" {
					wantScope := []string{"-g"}
					if scopeIndex == 1 {
						wantScope = []string{"-t", harnessSessionName}
					}
					want := append(append([]string{"set-environment"}, wantScope...), name, "static-token")
					if !reflect.DeepEqual(call, want) {
						t.Errorf("static token call = %v, want %v", call, want)
					}
				} else if call[len(call)-2] != "-u" || call[len(call)-1] != name {
					t.Errorf("dynamic token call did not unset %s: %v", name, call)
				}
			}
		}
	})

	t.Run("waits until idle", func(t *testing.T) {
		var busy atomic.Bool
		busy.Store(true)
		r := &harnessRotator{resumeCmd: "run --continue", isIdle: func() bool { return !busy.Load() }, pollInterval: time.Millisecond, maxWait: time.Second}
		respawned := false
		r.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
			if args[0] == "respawn-pane" {
				respawned = true
			}
			return nil, nil
		}
		time.AfterFunc(10*time.Millisecond, func() { busy.Store(false) })
		if err := r.RotateGitHubToken(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !respawned {
			t.Fatal("expected respawn after becoming idle")
		}
	})

	t.Run("cancel while waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		r := &harnessRotator{resumeCmd: "run --continue", isIdle: func() bool { return false }, pollInterval: time.Hour, maxWait: time.Minute}
		called := false
		r.tmux = func(context.Context, int, int, ...string) ([]byte, error) { called = true; return nil, nil }
		time.AfterFunc(10*time.Millisecond, cancel)
		if err := r.RotateGitHubToken(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if called {
			t.Fatal("tmux called after cancellation")
		}
	})

	t.Run("missing pane/session is success", func(t *testing.T) {
		for _, missing := range []string{"can't find session", "can't find pane"} {
			r := &harnessRotator{resumeCmd: "run --continue", tmux: func(context.Context, int, int, ...string) ([]byte, error) {
				return []byte(missing), errors.New("tmux failed")
			}}
			if err := r.RotateGitHubToken(context.Background()); err != nil {
				t.Errorf("%q: %v", missing, err)
			}
		}
	})

	t.Run("real tmux error propagates", func(t *testing.T) {
		want := errors.New("permission denied")
		r := &harnessRotator{resumeCmd: "run --continue", tmux: func(context.Context, int, int, ...string) ([]byte, error) {
			return []byte("permission denied"), want
		}}
		if err := r.RotateGitHubToken(context.Background()); !errors.Is(err, want) {
			t.Fatalf("got %v, want wrapped %v", err, want)
		}
	})
}

func TestHarnessResumeCommandFromConfig(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".scion", "harness", "config.yaml")
	if got := harnessResumeCommand(home, nil); got != "" {
		t.Fatalf("missing config: got %q, want empty", got)
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("command:\n  base: [copilot, --allow-all]\n  resume_flag: --continue\n  task_flag: -i\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantPrefix := "sh -c "
	got := harnessResumeCommand(home, nil)
	decodedWords, ok := parseShellWords(strings.TrimPrefix(got, "sh -c "))
	decoded := ""
	if ok && len(decodedWords) == 1 {
		decoded = decodedWords[0]
	}
	if !ok || len(decodedWords) != 1 || !strings.HasPrefix(got, wantPrefix) || !strings.Contains(decoded, state.HarnessTailFile) || !strings.Contains(decoded, state.HarnessExitCodeFile) || !strings.Contains(decoded, "'copilot' '--allow-all' '--continue'") {
		t.Fatalf("fallback command missing config argv or recording wrapper: %q", got)
	}
	if err := os.WriteFile(configPath, []byte("command:\n  base: [copilot]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := harnessResumeCommand(home, nil); got != "" {
		t.Fatalf("missing resume_flag: got %q, want empty", got)
	}
}

func TestBuildHarnessResumeCommand(t *testing.T) {
	got := buildHarnessResumeCommand([]string{"agent", "--input", "do this", "--verbose"}, "--continue", "--input")
	want := "'agent' '--verbose' '--continue'"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = buildHarnessResumeCommand([]string{"agent", "--continue"}, "--continue", "")
	if strings.Count(got, "--continue") != 1 {
		t.Fatalf("resume flag duplicated: %q", got)
	}
	got = buildHarnessResumeCommand([]string{"agent", "a'b"}, "", "")
	if got != "'agent' 'a'\\''b'" {
		t.Fatalf("argument was not shell quoted: %q", got)
	}
}

func TestHarnessResumeCommandPreservesEffectiveLaunchArgs(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".scion", "harness", "config.yaml")
	requireDir := filepath.Dir(configPath)
	if err := os.MkdirAll(requireDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("command:\n  base: [copilot]\n  task_flag: -i\n  resume_flag: --continue\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	launch := "'copilot' '--model' 'claude-opus-5.5' '--extra-flag' '-i' 'initial task'"
	wrapper := launch + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
	child := []string{"sh", "-c", tmuxAgentWindowShPrefix + shellQuoteSingle(wrapper)[1:] + " \\; set-option"}
	got := harnessResumeCommand(home, child)
	decodedWords, ok := parseShellWords(strings.TrimPrefix(got, "sh -c "))
	if !ok || len(decodedWords) != 1 {
		t.Fatalf("resume command is not wrapped in sh -c single quotes: %q", got)
	}
	decoded := decodedWords[0]
	for _, expected := range []string{"'copilot' '--model' 'claude-opus-5.5' '--extra-flag' '--continue'", state.HarnessTailFile, state.HarnessExitCodeFile, "scion_hrc=$?", "umask 077", "capture-pane -p -J -S -40"} {
		if !strings.Contains(decoded, expected) {
			t.Errorf("resume wrapper missing %q: %s", expected, decoded)
		}
	}
	if strings.Contains(decoded, "initial task") || strings.Count(decoded, "--continue") != 1 {
		t.Fatalf("one-shot task retained or resume duplicated: %s", decoded)
	}
}

func TestHarnessResumeCommandUnwrapsShArgv(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".scion", "harness", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("command:\n  base: [fallback]\n  task_flag: -i\n  resume_flag: --continue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launch := "sh -c " + shellQuoteSingle("exec copilot-wrapper \"$@\"") + " copilot-wrapper --model claude-opus-5.5 --extra-flag -i 'initial task'"
	wrapper := launch + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
	child := []string{"sh", "-c", tmuxAgentWindowShPrefix + shellQuoteSingle(wrapper)[1:] + " \\; set-option"}
	got := harnessResumeCommand(home, child)
	decodedWords, ok := parseShellWords(strings.TrimPrefix(got, "sh -c "))
	if !ok || len(decodedWords) != 1 {
		t.Fatalf("resume command is not wrapped: %q", got)
	}
	decoded := decodedWords[0]
	for _, expected := range []string{"'sh' '-c' 'exec copilot-wrapper \"$@\"' 'copilot-wrapper' '--model' 'claude-opus-5.5' '--extra-flag' '--continue'", state.HarnessTailFile, state.HarnessExitCodeFile} {
		if !strings.Contains(decoded, expected) {
			t.Errorf("resume wrapper missing %q: %s", expected, decoded)
		}
	}
	if strings.Contains(decoded, "initial task") {
		t.Fatalf("one-shot task retained: %s", decoded)
	}
}

func TestHarnessResumeCommandConsumesStagedArgv(t *testing.T) {
	home := t.TempDir()
	stagedPath := filepath.Join(home, ".scion", "harness", "inputs", "resume-argv.json")
	if err := os.MkdirAll(filepath.Dir(stagedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedPath, []byte(`{"argv":["claude","--continue","--model","opus"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := harnessResumeCommand(home, nil)
	decodedWords, ok := parseShellWords(strings.TrimPrefix(got, "sh -c "))
	if !ok || len(decodedWords) != 1 {
		t.Fatalf("staged resume command is not wrapped: %q", got)
	}
	decoded := decodedWords[0]
	if !strings.Contains(decoded, "'claude' '--continue' '--model' 'opus'") || strings.Count(decoded, "--continue") != 1 || strings.Contains(decoded, "initial task") {
		t.Fatalf("staged argv was changed or resume duplicated: %s", decoded)
	}
}

func TestHarnessResumeCommandRejectsNoAuthCommands(t *testing.T) {
	for _, command := range []string{"exec bash", "printf 'no auth'; exec bash"} {
		wrapper := command + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
		child := []string{"/bin/sh", "-c", tmuxAgentWindowBinShPrefix + shellQuoteSingle(wrapper)[1:] + " \\; set-option"}
		if got := harnessResumeCommand(t.TempDir(), child); got != "" {
			t.Errorf("no-auth command %q produced resume command %q", command, got)
		}
	}
}

func TestExtractHarnessCommandLineAcceptsBinShShapes(t *testing.T) {
	for _, outerShell := range []string{"sh", "/bin/sh"} {
		for _, prefix := range []string{tmuxAgentWindowShPrefix, tmuxAgentWindowBinShPrefix} {
			wrapper := "'claude' '--continue'"
			child := []string{outerShell, "-c", prefix + shellQuoteSingle(wrapper)[1:] + " \\; set-option"}
			got, ok := extractHarnessCommandLine(child)
			if !ok || got != wrapper {
				t.Errorf("shape outer=%q prefix=%q: got %q, %t", outerShell, prefix, got, ok)
			}
		}
	}
}

func TestExtractHarnessCommandLineRejectsShellPrograms(t *testing.T) {
	command := "scion_start=$(date +%s); scion_a0=$(printf '%s' x); if [ -n \"$scion_start\" ]; then exec bash; fi"
	wrapper := command + "; scion_hrc=$?; (umask 077; tmux capture-pane -p -J -S -40 -t \"$TMUX_PANE\" > " + state.HarnessTailFile + ") 2>/dev/null; echo $scion_hrc > " + state.HarnessExitCodeFile
	child := []string{"sh", "-c", tmuxAgentWindowShPrefix + shellQuoteSingle(wrapper)[1:] + " \\; set-option"}
	if got, ok := extractHarnessCommandLine(child); ok || got != "" {
		t.Fatalf("shell program parsed as argv: got %q, %t", got, ok)
	}
}

func TestExtractHarnessCommandLineRejectsNonTmux(t *testing.T) {
	if got, ok := extractHarnessCommandLine([]string{"sh", "-c", "echo hello"}); ok || got != "" {
		t.Fatalf("got %q, %t; want empty, false", got, ok)
	}
}
