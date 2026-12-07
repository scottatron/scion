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

//go:build unix

package commands

import (
	"context"
	"os"
	"os/exec"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
)

// runTmuxAsAgent runs tmux as the agent user (init is root; the tmux server
// belongs to the agent), bounded by harnessPaneCaptureTimeout.
func runTmuxAsAgent(ctx context.Context, uid, gid int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, harnessPaneCaptureTimeout)
	defer cancel()
	tmuxPath, err := rootexec.Resolve("tmux")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, tmuxPath, args...)
	var extra []string
	if dir, ok := os.LookupEnv("TMUX_TMPDIR"); ok {
		extra = append(extra, "TMUX_TMPDIR="+dir)
	}
	cmd.Env = rootexec.Env(extra...)
	if uid > 0 && gid > 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: suppgroups.Credential(uint32(uid), uint32(gid))}
	}
	return procreap.CombinedOutputManaged(cmd)
}
