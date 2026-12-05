package scheduler

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func TestPendingFollowUpHonoursSetNext(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var calls atomic.Int32
	s.Add("job", time.Second, time.Now(), func(context.Context) {
		if calls.Add(1) == 1 {
			time.Sleep(1200 * time.Millisecond)
			s.SetNext("job", time.Now().Add(10*time.Second))
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Launch("job")
	time.Sleep(1500 * time.Millisecond)
	s.Stop(time.Second)
	if got := calls.Load(); got != 1 {
		t.Fatalf("job ran %d times; a pending follow-up ignored SetNext", got)
	}
}
