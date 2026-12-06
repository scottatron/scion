//go:build unix

package commands

import (
	"context"
	"errors"
	"testing"
)

func TestHarnessPaneStopper(t *testing.T) {
	var killed []int
	s := &harnessPaneStopper{
		panePID: func(context.Context, int, int) (int, error) { return 4242, nil },
		kill:    func(_ context.Context, pid, _ int) error { killed = append(killed, pid); return nil },
	}
	if err := s.StopHarnessPane(context.Background()); err != nil || len(killed) != 1 || killed[0] != 4242 {
		t.Fatalf("err=%v killed=%v", err, killed)
	}

	killed = nil
	s.panePID = func(context.Context, int, int) (int, error) { return 0, errors.New("no pane") }
	if err := s.StopHarnessPane(context.Background()); err != nil || len(killed) != 0 {
		t.Fatalf("missing pane must be a no-op: err=%v killed=%v", err, killed)
	}
}

func TestFilterOwned(t *testing.T) {
	owned := func(pid, uid int) bool { return pid == 100 || pid == 101 }
	got := filterOwned([]int{1, 100, 200, 101}, 1000, owned)
	if len(got) != 2 || got[0] != 100 || got[1] != 101 {
		t.Fatalf("got %v", got)
	}
	if got := filterOwned([]int{200}, 0, owned); len(got) != 1 {
		t.Fatalf("uid 0 keeps all: %v", got)
	}
}
