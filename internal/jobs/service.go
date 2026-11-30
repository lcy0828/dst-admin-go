package jobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"dont/internal/roomops"
	"dont/internal/servicelogs"
	"dont/shared"
)

var DefaultRetentionPolicy = RetentionPolicy{
	EventMaxAge: 7 * 24 * time.Hour,
	EventLimit:  10_000,
	JobMaxAge:   90 * 24 * time.Hour,
	JobLimit:    5_000,
}

type Broker struct {
	mu          sync.Mutex
	nextID      int
	subscribers map[int]chan struct{}
}

func NewBroker() *Broker {
	return &Broker{subscribers: make(map[int]chan struct{})}
}

func (b *Broker) Subscribe() (<-chan struct{}, func()) {
	b.mu.Lock()
	id := b.nextID
	b.nextID++
	channel := make(chan struct{}, 1)
	b.subscribers[id] = channel
	b.mu.Unlock()
	return channel, func() {
		b.mu.Lock()
		delete(b.subscribers, id)
		b.mu.Unlock()
	}
}

func (b *Broker) Publish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, subscriber := range b.subscribers {
		select {
		case subscriber <- struct{}{}:
		default:
		}
	}
}

type Service struct {
	submitMu            sync.Mutex
	paused              bool
	store               *Store
	broker              *Broker
	mu                  sync.Mutex
	runs                map[string]*jobRun
	completionMu        sync.RWMutex
	completionListeners []func(Job)
	lifecycleListeners  []func(Job)
}

type jobRunKey struct{}

type jobRun struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	committed bool
}

// CommitExecution marks the point after which cancellation must not interrupt
// a runner. If cancellation reached the runner first, execution must stop here.
func CommitExecution(ctx context.Context) error {
	if run, _ := ctx.Value(jobRunKey{}).(*jobRun); run != nil {
		run.mu.Lock()
		defer run.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		run.committed = true
	}
	return ctx.Err()
}

func NewService(store *Store, broker *Broker) (*Service, error) {
	if broker == nil {
		broker = NewBroker()
	}
	service := &Service{store: store, broker: broker, runs: make(map[string]*jobRun)}
	events, err := store.RecoverInterrupted()
	if err != nil {
		return nil, fmt.Errorf("recover interrupted jobs: %w", err)
	}
	if len(events) > 0 {
		broker.Publish()
	}
	return service, nil
}

func (s *Service) Submit(kind, roomID, worldID string, targets []TargetSpec, runner Runner) (Job, error) {
	if runner == nil {
		return Job{}, errors.New("job runner is required")
	}
	return s.SubmitFactory(kind, roomID, worldID, targets, func(Job) Runner { return runner })
}

func (s *Service) SubmitFactory(kind, roomID, worldID string, targets []TargetSpec, factory func(Job) Runner) (Job, error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if s.paused {
		return Job{}, ErrServiceBusy
	}
	if factory == nil {
		return Job{}, errors.New("job runner factory is required")
	}
	job, _, err := s.store.Create(kind, roomID, worldID, targets)
	if err != nil {
		return Job{}, err
	}
	runner := factory(job)
	if runner == nil {
		runner = func(context.Context, func(TargetResult)) error {
			return errors.New("job runner factory returned nil")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &jobRun{cancel: cancel}
	s.mu.Lock()
	s.runs[job.ID] = run
	s.mu.Unlock()
	s.broker.Publish()
	logJobEvent(job, "JOB_QUEUED", "info", "")
	ctx = context.WithValue(ctx, jobRunKey{}, run)
	go s.run(roomops.WithJob(ctx, job.ID, job.Kind), job.ID, runner)
	return job, nil
}

var ErrServiceBusy = errors.New("后台任务正在运行或系统正在应用配置，请稍后重试")

// PauseIfIdle closes admission atomically with checking active runners. It
// never cancels work and prevents schedulers racing a runtime replacement.
func (s *Service) PauseIfIdle() (func(), error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused || len(s.runs) != 0 {
		return nil, ErrServiceBusy
	}
	s.paused = true
	return func() { s.submitMu.Lock(); s.paused = false; s.submitMu.Unlock() }, nil
}

func (s *Service) Cancel(jobID string) (Job, error) {
	s.submitMu.Lock()
	s.mu.Lock()
	run := s.runs[jobID]
	s.mu.Unlock()
	s.submitMu.Unlock()
	if run != nil {
		run.mu.Lock()
		defer run.mu.Unlock()
		if run.committed {
			return Job{}, ErrNotCancelable
		}
	}
	job, _, err := s.store.RequestCancel(jobID)
	if err != nil {
		return Job{}, err
	}
	if run != nil {
		run.cancel()
	}
	s.broker.Publish()
	return job, nil
}

func (s *Service) Get(jobID string) (Job, error) { return s.store.Get(jobID) }

func (s *Service) UpdateProgress(jobID string, progress int, message string) (Job, error) {
	job, event, err := s.store.UpdateProgress(jobID, progress, message)
	if err == nil && event.ID != 0 {
		s.broker.Publish()
	}
	return job, err
}

func (s *Service) UpdateProgressDetail(jobID string, update ProgressUpdate) (Job, error) {
	job, event, err := s.store.UpdateProgressDetail(jobID, update)
	if err == nil && event.stageChanged {
		logJobEvent(job, "JOB_STAGE_CHANGED", "info", update.Message)
	}
	if err == nil && event.ID != 0 {
		s.broker.Publish()
	}
	return job, err
}

func (s *Service) List(filter ListFilter) ([]Job, int, error) { return s.store.List(filter) }

func (s *Service) EventsAfter(afterID int64, limit int) ([]Event, error) {
	return s.store.EventsAfter(afterID, limit)
}

func (s *Service) EventWindow() (EventWindow, error) { return s.store.EventWindow() }

func (s *Service) Prune(policy RetentionPolicy) (RetentionResult, error) {
	return s.store.Prune(policy)
}

func (s *Service) RunRetention(ctx context.Context, interval time.Duration, policy RetentionPolicy) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.Prune(policy)
		}
	}
}

func (s *Service) Subscribe() (<-chan struct{}, func()) { return s.broker.Subscribe() }

// Notify wakes the shared SSE stream for non-Job domain changes. Consumers
// refetch authoritative resources after receiving the refresh event.
func (s *Service) Notify() { s.broker.Publish() }

// Completion listeners consume the persisted terminal result, once per run.
// They must enqueue work rather than performing network requests here.
func (s *Service) AddCompletionListener(listener func(Job)) {
	if listener == nil {
		return
	}
	s.completionMu.Lock()
	s.completionListeners = append(s.completionListeners, listener)
	s.completionMu.Unlock()
}

func (s *Service) notifyCompletion(job Job) {
	s.completionMu.RLock()
	listeners := append([]func(Job){}, s.completionListeners...)
	s.completionMu.RUnlock()
	for _, listener := range listeners {
		func() {
			defer func() {
				if recover() != nil {
					log.Print("[Jobs] completion listener failed")
				}
			}()
			listener(job)
		}()
	}
}

func (s *Service) run(ctx context.Context, jobID string, runner Runner) {
	defer func() {
		s.mu.Lock()
		run := s.runs[jobID]
		delete(s.runs, jobID)
		s.mu.Unlock()
		if run != nil {
			run.cancel()
		}
	}()
	if running, _, err := s.store.MarkRunning(jobID); err != nil {
		return
	} else {
		logJobEvent(running, "JOB_RUNNING", "info", "")
		s.notifyLifecycle(running)
	}
	s.broker.Publish()
	report := func(result TargetResult) {
		if recorded, _, err := s.store.RecordTarget(jobID, result); err == nil {
			if result.Error != nil {
				logJobEvent(recorded, result.Error.Code, "error", result.Error.Message)
			}
			s.broker.Publish()
		}
	}
	runnerErr := runner(ctx, report)
	job, getErr := s.store.Get(jobID)
	if getErr != nil {
		return
	}
	for _, target := range job.Targets {
		if target.Status != StatusRunning {
			continue
		}
		result := TargetResult{TargetID: target.TargetID, Status: StatusFailed, Error: &Error{Code: "RUNNER_ABORTED", Message: "目标未返回执行结果"}}
		if ctx.Err() != nil {
			result.Status = StatusCanceled
			result.Error = &Error{Code: "JOB_CANCELED", Message: "任务已取消"}
		}
		if _, _, err := s.store.RecordTarget(jobID, result); err == nil {
			s.broker.Publish()
		}
	}
	if completed, _, err := s.store.Complete(jobID, runnerErr, ctx.Err() != nil); err == nil {
		s.broker.Publish()
		level := "info"
		if completed.Status == StatusFailed {
			level = "error"
		}
		logJobEvent(completed, "JOB_COMPLETED", level, "")
		s.notifyCompletion(completed)
		s.notifyLifecycle(completed)
	}
}

func logJobEvent(job Job, code, level, message string) {
	if message == "" {
		message = job.Kind + ": " + string(job.Status)
		if job.Error != nil {
			message += " " + job.Error.Message
		}
	}
	servicelogs.Emit(shared.ServiceLogEntry{Level: level, Code: code, Message: message, JobID: job.ID, RoomID: job.RoomID, WorldID: job.WorldID, OperationID: job.Kind})
}

// AddLifecycleListener observes persisted running and terminal states only.
func (s *Service) AddLifecycleListener(listener func(Job)) {
	s.completionMu.Lock()
	defer s.completionMu.Unlock()
	s.lifecycleListeners = append(s.lifecycleListeners, listener)
}
func (s *Service) notifyLifecycle(job Job) {
	s.completionMu.RLock()
	listeners := append([]func(Job){}, s.lifecycleListeners...)
	s.completionMu.RUnlock()
	for _, listener := range listeners {
		func() {
			defer func() {
				if recover() != nil {
					log.Print("[Jobs] lifecycle listener failed")
				}
			}()
			listener(job)
		}()
	}
}
