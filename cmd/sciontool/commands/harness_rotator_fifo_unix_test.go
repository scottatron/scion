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
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestHarnessResumeCommandRejectsFIFO(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".scion", "harness", "inputs", "resume-argv.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan string, 1)
	go func() { result <- harnessResumeCommand(home, nil, false) }()
	select {
	case got := <-result:
		if got != "" {
			t.Fatalf("accepted FIFO: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("reading FIFO blocked")
	}
}
