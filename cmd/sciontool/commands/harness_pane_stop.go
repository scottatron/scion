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
	"strconv"
	"strings"
)

// tmuxPanePIDFunc returns the PID of the process running in the harness pane.
type tmuxPanePIDFunc func(ctx context.Context, uid, gid int) (int, error)

// killTreeFunc terminates pid and all its descendants.
// uid > 0 restricts the kill to processes owned by that uid.
type killTreeFunc func(ctx context.Context, pid, uid int) error

// harnessPaneStopper implements hub.PaneStopper by killing the process tree
// of the scion:agent tmux pane. It leaves the tmux session alive so a later
// rotation can respawn the pane.
type harnessPaneStopper struct {
	uid, gid int
	panePID  tmuxPanePIDFunc
	kill     killTreeFunc
}

func newHarnessPaneStopper(uid, gid int) *harnessPaneStopper {
	return &harnessPaneStopper{uid: uid, gid: gid, panePID: harnessPanePID, kill: killProcessTree}
}

// StopHarnessPane stops the active harness pane's process tree. A missing
// pane is not an error: there is nothing left to stop.
func (s *harnessPaneStopper) StopHarnessPane(ctx context.Context) error {
	pid, err := s.panePID(ctx, s.uid, s.gid)
	if err != nil || pid <= 1 {
		return nil
	}
	return s.kill(ctx, pid, s.uid)
}

func parsePanePID(out []byte) (int, error) {
	return strconv.Atoi(strings.TrimSpace(string(out)))
}
