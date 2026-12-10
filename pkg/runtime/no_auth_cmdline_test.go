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

package runtime

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// TestHarnessCmdLine_CopilotNoAuthRunsNoCopilot (HC2): from the shipped
// Copilot config.yaml, the no-auth line prints the sign-in message and starts
// a shell; it runs no copilot command (no automatic login).
func TestHarnessCmdLine_CopilotNoAuthRunsNoCopilot(t *testing.T) {
	data, err := fs.ReadFile(harnessesEmbed.FS, "copilot/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	nac := entry.NoAuthConfig
	if nac == nil || nac.Behavior != "drop-to-shell" || nac.Message == "" {
		t.Fatalf("copilot no_auth = %+v, want drop-to-shell with a message", nac)
	}

	// As the agent manager fills RunConfig for a drop-to-shell no-auth start.
	cfg := RunConfig{NoAuth: true, NoAuthMessage: nac.Message, NoAuthCommand: nac.Command}
	got, ok := harnessCmdLine(cfg, harnessCmdLineOptions{})
	want := "printf '%s\\n' " + shellQuote(nac.Message) + "; exec bash"
	if !ok || got != want {
		t.Fatalf("harnessCmdLine = %q, %v; want %q", got, ok, want)
	}
	// The message itself names copilot login as an instruction; nothing
	// outside it may.
	if rest := strings.Replace(got, shellQuote(nac.Message), "", 1); strings.Contains(rest, "copilot") {
		t.Fatalf("no-auth line runs copilot: %q", rest)
	}
}

type copilotNoAuthTestHarness struct {
	mockHarness
}

func (*copilotNoAuthTestHarness) Name() string { return "copilot" }

func (*copilotNoAuthTestHarness) GetCommand(task string, resume bool, args []string) []string {
	command := []string{"printf", "%s\\n"}
	if resume {
		command = append(command, "--continue")
	}
	return append(append(command, args...), task)
}

func TestHarnessCmdLine_CopilotNoAuthUsesProvisionedUserOAuth(t *testing.T) {
	for _, tc := range []struct {
		name, marker, token string
		directory           bool
		resume, wantHarness bool
	}{
		{name: "task", marker: "1", token: "ghu_test\n", wantHarness: true},
		{name: "resume", marker: "1", token: "ghu_test", resume: true, wantHarness: true},
		{name: "missing token", marker: "1"},
		{name: "empty token", marker: "1", token: "\n"},
		{name: "installation token", marker: "1", token: "ghs_test"},
		{name: "missing marker", token: "ghu_test"},
		{name: "directory", marker: "1", directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokenPath := filepath.Join(t.TempDir(), "github token")
			switch {
			case tc.directory:
				if err := os.Mkdir(tokenPath, 0o700); err != nil {
					t.Fatal(err)
				}
			case tc.token != "":
				if err := os.WriteFile(tokenPath, []byte(tc.token), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			const task = "task with 'quotes' and $vars"
			line, ok := harnessCmdLine(RunConfig{
				NoAuth:        true,
				NoAuthMessage: "capture auth",
				NoAuthCommand: "exit 0",
				Harness:       &copilotNoAuthTestHarness{},
				Task:          task,
				Resume:        tc.resume,
				CommandArgs:   []string{"extra arg"},
			}, harnessCmdLineOptions{})
			if !ok {
				t.Fatal("missing launch command")
			}
			cmd := exec.Command("sh", "-c", line)
			cmd.Env = append(os.Environ(),
				"SCION_COPILOT_GITHUB_USER_OAUTH="+tc.marker,
				"SCION_GITHUB_TOKEN_PATH="+tokenPath,
			)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("launch failed: %v\n%s", err, output)
			}
			want := "capture auth\n"
			if tc.wantHarness {
				want = "extra arg\n" + task + "\n"
				if tc.resume {
					want = "--continue\n" + want
				}
			}
			if string(output) != want {
				t.Fatalf("launch output = %q, want %q", output, want)
			}
		})
	}
}
