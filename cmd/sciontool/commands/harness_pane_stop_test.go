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
	"strings"
	"testing"
)

func TestHarnessPaneStopper(t *testing.T) {
	var got []string
	s := &harnessPaneStopper{uid: 1000, gid: 1000}
	run := func(out string, err error) {
		s.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
			if args[0] == "respawn-pane" && args[3] == shellPaneTarget {
				return nil, nil
			}
			got = args
			return []byte(out), err
		}
	}

	run("", nil)
	if err := s.StopHarnessPane(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0] != "respawn-pane" || got[1] != "-k" || got[3] != harnessPaneTarget || !strings.Contains(got[4], "env -u GITHUB_TOKEN -u GH_TOKEN -u COPILOT_GITHUB_TOKEN") {
		t.Fatalf("must respawn (not kill) the pane: %v", got)
	}

	run("can't find window: agent", errors.New("exit 1"))
	if err := s.StopHarnessPane(context.Background()); err != nil {
		t.Fatalf("missing pane is not an error: %v", err)
	}

	for _, out := range []string{"error connecting to /tmp/tmux-1000/default (Permission denied)", "", "permission denied", "error: something else"} {
		run(out, errors.New("failed"))
		if err := s.StopHarnessPane(context.Background()); err == nil {
			t.Fatalf("output %q: tmux failure must be returned so cutoff retries", out)
		}
	}
}

func TestHarnessPaneStopper_ClearsTokenEnvFirst(t *testing.T) {
	var calls [][]string
	s := &harnessPaneStopper{tmux: func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return nil, nil
	}}
	if err := s.StopHarnessPane(context.Background()); err != nil {
		t.Fatal(err)
	}
	joined := make([]string, len(calls))
	for i, c := range calls {
		joined[i] = strings.Join(c[:min(len(c), 5)], " ")
	}
	all := strings.Join(joined, "|")
	for _, want := range []string{"set-environment -g -u GITHUB_TOKEN", "set-environment -t scion -u COPILOT_GITHUB_TOKEN", "set-environment -g -u GH_TOKEN"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in %s", want, all)
		}
	}
	last2 := calls[len(calls)-2:]
	if last2[0][0] != "respawn-pane" || last2[0][3] != harnessPaneTarget || last2[1][0] != "respawn-pane" || last2[1][3] != shellPaneTarget {
		t.Fatalf("harness then shell must be respawned after the env clear: %v", calls)
	}

	// A failed shell respawn fails the cutoff; a missing shell window does not.
	for out, wantErr := range map[string]bool{"permission denied": true, "can't find window: shell": false} {
		s.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
			if args[0] == "respawn-pane" && args[3] == shellPaneTarget {
				return []byte(out), errors.New("exit 1")
			}
			return nil, nil
		}
		if err := s.StopHarnessPane(context.Background()); (err != nil) != wantErr {
			t.Fatalf("shell output %q: err=%v", out, err)
		}
	}

	// A failed clear fails the cutoff and skips the respawn.
	n := 0
	s.tmux = func(_ context.Context, _, _ int, args ...string) ([]byte, error) {
		n++
		return []byte("permission denied"), errors.New("failed")
	}
	if err := s.StopHarnessPane(context.Background()); err == nil || n != 1 {
		t.Fatalf("err=%v calls=%d", err, n)
	}
}
