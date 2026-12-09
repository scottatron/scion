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

package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agentplugin"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func TestStageHarnessResumeArgv(t *testing.T) {
	const resumeArgvRel = agentplugin.InputsRel + "/resume-argv.json"

	tests := []struct {
		name       string
		command    config.HarnessCommandConfig
		noAuth     bool
		wantArgv   []string
		wantAbsent bool
	}{
		{
			name: "positional task is omitted",
			command: config.HarnessCommandConfig{
				Base: []string{"claude"}, ResumeFlag: "--continue",
			},
			wantArgv: []string{"claude", "--continue", "--model", "opus", "--verbose"},
		},
		{
			name: "flag task is omitted",
			command: config.HarnessCommandConfig{
				Base: []string{"copilot"}, ResumeFlag: "--continue", TaskFlag: "-i",
			},
			wantArgv: []string{"copilot", "--continue", "--model", "opus", "--verbose"},
		},
		{
			name: "no auth removes stale argv",
			command: config.HarnessCommandConfig{
				Base: []string{"claude"}, ResumeFlag: "--continue",
			},
			noAuth: true, wantAbsent: true,
		},
		{
			name:       "unsupported resume removes stale argv",
			command:    config.HarnessCommandConfig{Base: []string{"claude"}},
			wantAbsent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentHome := t.TempDir()
			resumePath := filepath.Join(agentHome, filepath.FromSlash(resumeArgvRel))
			if err := os.MkdirAll(filepath.Dir(resumePath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(resumePath, []byte(`{"argv":["stale"]}`), 0o600); err != nil {
				t.Fatal(err)
			}

			entry := config.HarnessConfigEntry{
				Harness:     "generic",
				Command:     &tt.command,
				Provisioner: &config.HarnessProvisionerConfig{},
			}
			h, err := harness.NewContainerScriptHarness("synthetic", entry)
			if err != nil {
				t.Fatal(err)
			}

			commandArgs := []string{"--model", "opus", "--verbose"}
			if err := stageHarnessResumeArgv(agentHome, tt.noAuth, h, commandArgs); err != nil {
				t.Fatalf("stageHarnessResumeArgv() error = %v", err)
			}

			data, err := os.ReadFile(resumePath)
			if tt.wantAbsent {
				if err == nil {
					t.Fatalf("resume argv still exists: %s", data)
				}
				if !os.IsNotExist(err) {
					t.Fatalf("read staged resume argv: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("read staged resume argv: %v", err)
			}
			var got struct {
				Argv []string `json:"argv"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("decode staged resume argv: %v", err)
			}
			if !reflect.DeepEqual(got.Argv, tt.wantArgv) {
				t.Errorf("staged argv = %#v, want %#v", got.Argv, tt.wantArgv)
			}
			if info, err := os.Stat(resumePath); err != nil {
				t.Fatal(err)
			} else if info.Mode().Perm() != 0o600 {
				t.Errorf("staged mode = %04o, want 0600", info.Mode().Perm())
			}
		})
	}
}

func TestResumeArgumentsExcludeTopLevelTask(t *testing.T) {
	cfg := &api.ScionConfig{TaskFlag: "--prompt", CommandArgs: []string{"--verbose"}}
	_, launch := resolveBaseCommandInputs(cfg, nil, "one-shot task")
	_, resume := resolveBaseCommandInputs(cfg, nil, "")
	if !reflect.DeepEqual(launch, []string{"--verbose", "--prompt", "one-shot task"}) {
		t.Fatalf("launch args = %q", launch)
	}
	if got := modelCommandArgs("opus", resume); !reflect.DeepEqual(got, []string{"--model", "opus", "--verbose"}) {
		t.Fatalf("resume args = %q", got)
	}
}
