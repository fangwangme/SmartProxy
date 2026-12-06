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

func TestRemoveCancelsRunningTaskAndDropsPendingFollowUp(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 1)
	var calls atomic.Int32
	s.Add("job", time.Hour, time.Now().Add(time.Hour), func(ctx context.Context) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Launch("job")
	<-started
	s.Launch("job") // queue an immediate follow-up that must be dropped
	s.Remove("job")
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Remove did not cancel the running task")
	}
	time.Sleep(100 * time.Millisecond)
	s.Stop(time.Second)
	if got := calls.Load(); got != 1 {
		t.Fatalf("removed job ran %d times, want 1", got)
	}
}

func TestReplaceCancelsTheOldTaskAndIgnoresItsSetNext(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	old := s.Add("job", time.Hour, time.Now().Add(time.Hour), func(ctx context.Context) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- struct{}{}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Launch("job")
	<-started

	future := time.Now().Add(2 * time.Hour)
	replacement := s.Add("job", time.Hour, future, func(context.Context) {})
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("replacing the task did not cancel the old invocation")
	}
	if s.Current(old) {
		t.Fatal("the replaced task is still current")
	}
	s.SetNextTask(old, time.Now())
	s.mu.Lock()
	got := replacement.next
	s.mu.Unlock()
	if !got.Equal(future) {
		t.Fatalf("stale SetNextTask moved the replacement to %v, want %v", got, future)
	}
	s.Stop(time.Second)
}

func TestStopDoesNotLaunchAPendingFollowUp(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	started := make(chan struct{}, 2)
	var calls atomic.Int32
	s.Add("job", time.Hour, time.Now().Add(time.Hour), func(ctx context.Context) {
		calls.Add(1)
		started <- struct{}{}
		<-ctx.Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Launch("job")
	<-started
	s.Launch("job") // a queued follow-up that shutdown must drop
	s.Stop(2 * time.Second)
	if got := calls.Load(); got != 1 {
		t.Fatalf("job ran %d times during shutdown, want 1", got)
	}
}

func TestLaunchAfterStopDoesNotRun(t *testing.T) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	started := make(chan struct{}, 1)
	s.Add("job", time.Hour, time.Now().Add(time.Hour), func(context.Context) {
		started <- struct{}{}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Stop(time.Second)

	s.Launch("job")
	select {
	case <-started:
		t.Fatal("a launch after Stop started the task")
	case <-time.After(100 * time.Millisecond):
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
