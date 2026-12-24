package worker

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

type redispatchFunc func() (int, error)

func (f redispatchFunc) RedispatchDue(context.Context, time.Time) (int, error) { return f() }

func TestSweeperSurvivesErrorsAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	sweeper := NewSweeper(slog.New(slog.DiscardHandler), redispatchFunc(func() (int, error) {
		if calls++; calls == 3 {
			cancel()
		}
		return 0, errors.New("fila fora do ar")
	}), time.Millisecond)

	done := make(chan struct{})
	go func() { defer close(done); sweeper.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("o sweeper não parou depois do cancelamento")
	}
	if calls != 3 {
		t.Fatalf("%d varreduras, esperava 3", calls)
	}
}
