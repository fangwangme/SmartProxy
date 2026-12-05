package scheduler

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func TestLaunchWhileRunningRunsAgainWithoutWaitingForThePeriodicSlot(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	s.Add("job", time.Hour, time.Now().Add(time.Hour), func(context.Context) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-release
			return
		}
		started <- struct{}{}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Launch("job")
	<-started
	s.Launch("job")
	close(release)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("explicit Launch did not run again after the first invocation finished")
	}
	s.Stop(time.Second)
	if got := calls.Load(); got != 2 {
		t.Fatalf("job ran %d times, want 2", got)
	}
}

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
