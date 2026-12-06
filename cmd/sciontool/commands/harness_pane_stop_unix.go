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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
)

const harnessPaneStopGrace = 2 * time.Second

// harnessPanePID asks tmux, as the agent user, for the harness pane's PID.
func harnessPanePID(ctx context.Context, uid, gid int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, harnessPaneCaptureTimeout)
	defer cancel()
	tmuxPath, err := rootexec.Resolve("tmux")
	if err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, tmuxPath, "display-message", "-p", "-t", harnessPaneTarget, "#{pane_pid}")
	var extra []string
	if dir, ok := os.LookupEnv("TMUX_TMPDIR"); ok {
		extra = append(extra, "TMUX_TMPDIR="+dir)
	}
	cmd.Env = rootexec.Env(extra...)
	if uid > 0 && gid > 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: suppgroups.Credential(uint32(uid), uint32(gid))}
	}
	out, err := procreap.OutputManaged(cmd)
	if err != nil {
		return 0, err
	}
	return parsePanePID(out)
}

// processDescendants lists pid's descendants (children before grandchildren)
// from /proc; it returns none where /proc is unavailable.
func processDescendants(pid int) []int {
	entries, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	for _, e := range entries {
		data, err := os.ReadFile(e)
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may contain spaces and parens.
		s := string(data)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			continue
		}
		ppid, err1 := strconv.Atoi(f[1])
		self, err2 := strconv.Atoi(filepath.Base(filepath.Dir(e)))
		if err1 != nil || err2 != nil {
			continue
		}
		children[ppid] = append(children[ppid], self)
	}
	var out []int
	queue := []int{pid}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range children[p] {
			out = append(out, c)
			queue = append(queue, c)
		}
	}
	return out
}

// procOwnedBy reports whether pid exists and is owned by uid.
func procOwnedBy(pid, uid int) bool {
	fi, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// filterOwned keeps the pids owned by uid; with uid <= 0 it keeps all.
func filterOwned(pids []int, uid int, owned func(pid, uid int) bool) []int {
	if uid <= 0 {
		return pids
	}
	var out []int
	for _, p := range pids {
		if p > 1 && p != os.Getpid() && owned(p, uid) {
			out = append(out, p)
		}
	}
	return out
}

// killProcessTree SIGTERMs pid and its descendants, then SIGKILLs any that
// survive the grace period. init runs as root and pid comes from the
// agent-controlled tmux server, so with uid > 0 only processes owned by that
// uid are signalled (descendants come from the /proc parent links of pid).
func killProcessTree(ctx context.Context, pid, uid int) error {
	pids := filterOwned(append([]int{pid}, processDescendants(pid)...), uid, procOwnedBy)
	if len(pids) == 0 {
		return nil
	}
	for _, p := range pids {
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	select {
	case <-ctx.Done():
	case <-time.After(harnessPaneStopGrace):
	}
	for _, p := range pids {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	return nil
}
