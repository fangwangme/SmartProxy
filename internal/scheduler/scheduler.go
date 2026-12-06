// Package scheduler runs periodic work as single flights with one pending
// follow-up.
package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Task is one periodic job.
type Task struct {
	Name     string
	Interval time.Duration
	Run      func(context.Context)

	next             time.Time
	running          bool
	pending          bool
	pendingImmediate bool
	cancel           context.CancelFunc
	removed          bool
}

// Scheduler runs tasks on a one-second tick and reports pending work.
type Scheduler struct {
	mu     sync.Mutex
	tasks  map[string]*Task
	logger *slog.Logger
	stop   chan struct{}
	wg     sync.WaitGroup

	runCtx    context.Context
	runCancel context.CancelFunc
}

// New builds an empty scheduler.
func New(logger *slog.Logger) *Scheduler {
	return &Scheduler{tasks: map[string]*Task{}, logger: logger, stop: make(chan struct{})}
}

// Add registers or replaces a task. next is when its first run is due.
// Replacing a running task cancels it and marks it removed, so a stale
// invocation can neither relaunch itself nor change the replacement's next
// run.
func (s *Scheduler) Add(name string, interval time.Duration, next time.Time, run func(context.Context)) *Task {
	task := &Task{Name: name, Interval: interval, Run: run, next: next}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.tasks[name]; old != nil {
		old.removed = true
		if old.cancel != nil {
			old.cancel()
		}
	}
	s.tasks[name] = task
	return task
}

// Remove drops a task and cancels a running invocation. The invocation's
// completion no longer counts as pending and cannot relaunch itself.
func (s *Scheduler) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.tasks[name]
	if task == nil {
		return
	}
	task.removed = true
	if task.cancel != nil {
		task.cancel()
	}
	delete(s.tasks, name)
}

// Has reports whether a task is registered.
func (s *Scheduler) Has(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tasks[name]
	return ok
}

// SetInterval updates a task's cadence; the next run is not moved.
func (s *Scheduler) SetInterval(name string, interval time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task := s.tasks[name]; task != nil {
		task.Interval = interval
	}
}

// SetNext moves a task's next due time.
func (s *Scheduler) SetNext(name string, next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task := s.tasks[name]; task != nil {
		task.next = next
	}
}

// SetNextTask moves a specific task's next due time. A task that has been
// removed or replaced is ignored, so a fetch that was running across a reload
// cannot move the replacement's schedule.
func (s *Scheduler) SetNextTask(task *Task, next time.Time) {
	if task == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[task.Name] != task {
		return
	}
	task.next = next
}

// NextRun reports a task's next due time.
func (s *Scheduler) NextRun(name string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, ok := s.tasks[name]
	if !ok {
		return time.Time{}, false
	}
	return task.next, true
}

// Current reports whether task is still the registered task for its name. A
// worker that was running across a reload uses it to avoid writing state that
// belongs to the replacement.
func (s *Scheduler) Current(task *Task) bool {
	if task == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tasks[task.Name] == task
}

// Launch asks for one immediate run. A running invocation gets one pending
// follow-up, never a queue of copies. Unlike a periodic follow-up, an explicit
// launch is not held back by the task's next scheduled time.
func (s *Scheduler) Launch(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task := s.tasks[name]
	if task == nil {
		return
	}
	if task.running {
		task.pendingImmediate = true
		return
	}
	s.launchLocked(task)
}

// Pending reports which tasks are running or have a follow-up queued.
func (s *Scheduler) Pending() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]bool, len(s.tasks))
	for name, task := range s.tasks {
		result[name] = task.running || task.pending || task.pendingImmediate
	}
	return result
}

// Start begins the tick loop.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	s.runCtx, s.runCancel = context.WithCancel(ctx)
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stop:
				return
			case now := <-ticker.C:
				s.tick(now)
			}
		}
	}()
}

func (s *Scheduler) tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, task := range s.tasks {
		if now.Before(task.next) {
			continue
		}
		if task.running {
			task.pending = true
			task.next = now.Add(task.Interval)
			continue
		}
		task.next = now.Add(task.Interval)
		s.launchLocked(task)
	}
}

func (s *Scheduler) launchLocked(task *Task) {
	if task.removed {
		return
	}
	task.running = true
	s.wg.Add(1)
	runCtx := s.runCtx
	if runCtx == nil {
		runCtx = context.Background()
	}
	// A fresh context per run: cancelling one task must not cancel siblings.
	ctx, cancel := context.WithCancel(runCtx)
	task.cancel = cancel
	go func(ctx context.Context) {
		defer s.wg.Done()
		defer cancel()
		task.Run(ctx)
		s.mu.Lock()
		task.running = false
		if task.cancel != nil {
			task.cancel = nil
		}
		immediate := task.pendingImmediate
		again := task.pending
		task.pending = false
		task.pendingImmediate = false
		removed := task.removed
		if removed {
			s.mu.Unlock()
			return
		}
		now := time.Now()
		switch {
		case immediate:
			// An explicit request runs regardless of the next periodic slot.
			// If a periodic slot is already due, the immediate run covers it.
			if !task.next.After(now) {
				task.next = now.Add(task.Interval)
			}
			s.launchLocked(task)
		case again && !task.next.After(now):
			// The owed periodic run starts now and moves the cadence forward,
			// so the next tick does not launch the same slot a second time.
			task.next = now.Add(task.Interval)
			s.launchLocked(task)
		}
		s.mu.Unlock()
	}(ctx)
}

// Stop cancels the loop and waits up to wait for running tasks.
func (s *Scheduler) Stop(wait time.Duration) {
	s.mu.Lock()
	if s.runCancel != nil {
		s.runCancel()
	}
	// Completion must not launch a pending follow-up after shutdown started:
	// it would race the WaitGroup's final Wait and keep the process alive.
	for _, task := range s.tasks {
		task.removed = true
	}
	s.mu.Unlock()
	close(s.stop)
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		s.logger.Warn("scheduler shutdown deadline reached with tasks still running")
	}
}
