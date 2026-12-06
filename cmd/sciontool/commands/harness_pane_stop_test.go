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
		kill:    func(_ context.Context, pid int) error { killed = append(killed, pid); return nil },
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
