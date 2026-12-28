package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/wardstone-project/wardstone/internal/domain"
)

// MaxAttempts bounds how often one job may be claimed, whether an earlier
// attempt crashed or was released after a transient failure.
const MaxAttempts = 3

const (
	firstRetryDelay = 30 * time.Second
	maxRetryDelay   = 10 * time.Minute
)

var ErrNoJob = errors.New("no job available")
var ErrLeaseLost = errors.New("job lease lost")

type Job struct {
	ID              domain.JobID
	Kind            string
	InvestigationID domain.InvestigationID
	Attempt         int
	LeaseOwner      string
}

type Queue interface {
	Claim(context.Context, string, time.Duration) (Job, error)
	Renew(context.Context, Job, time.Duration) error
	Complete(context.Context, Job) error
	Fail(context.Context, Job, string) error
	// Retry releases a leased job so it can be claimed again after the delay.
	Retry(context.Context, Job, string, time.Duration) error
}

// CanRetry reports whether an attempt that failed transiently may run again.
func (j Job) CanRetry() bool { return j.Attempt < MaxAttempts }

// transientFailure is implemented by errors that another attempt may resolve.
type transientFailure interface {
	error
	RetryDelay() time.Duration
}

func retryDelay(job Job, requested time.Duration) time.Duration {
	return min(max(requested, firstRetryDelay<<(max(job.Attempt, 1)-1)), maxRetryDelay)
}

type Handler interface {
	Run(context.Context, domain.InvestigationID) error
}

type Pool struct {
	queue        Queue
	handler      Handler
	logger       *slog.Logger
	workers      int
	lease        time.Duration
	pollInterval time.Duration
	poolID       string
}

func NewPool(queue Queue, handler Handler, logger *slog.Logger, workers int, lease, pollInterval time.Duration) (*Pool, error) {
	if queue == nil || handler == nil || logger == nil {
		return nil, errors.New("queue, handler, and logger are required")
	}
	if workers < 1 || lease <= 0 || pollInterval <= 0 {
		return nil, errors.New("workers, lease, and poll interval must be positive")
	}
	return &Pool{queue: queue, handler: handler, logger: logger, workers: workers, lease: lease, pollInterval: pollInterval, poolID: string(domain.NewJobID())}, nil
}

func (p *Pool) Run(ctx context.Context) error {
	var workers sync.WaitGroup
	workers.Add(p.workers)
	for i := 0; i < p.workers; i++ {
		go func(index int) {
			defer workers.Done()
			p.runWorker(ctx, fmt.Sprintf("%s-worker-%d", p.poolID, index+1))
		}(i)
	}
	<-ctx.Done()
	workers.Wait()
	return ctx.Err()
}

func (p *Pool) runWorker(ctx context.Context, name string) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		job, err := p.queue.Claim(ctx, name, p.lease)
		if errors.Is(err, ErrNoJob) {
			timer.Reset(p.pollInterval)
			continue
		}
		if err != nil {
			p.logger.Error("claim job", "worker", name, "error", err)
			timer.Reset(p.pollInterval)
			continue
		}
		job.LeaseOwner = name
		err = p.runJob(ctx, job)
		if errors.Is(err, context.Canceled) {
			return
		}
		var transient transientFailure
		if errors.As(err, &transient) && job.CanRetry() {
			delay := retryDelay(job, transient.RetryDelay())
			p.logger.Warn("investigation will retry", "investigation_id", job.InvestigationID, "job_id", job.ID, "attempt", job.Attempt, "delay", delay, "error", err)
			if retryErr := p.queue.Retry(context.WithoutCancel(ctx), job, err.Error(), delay); retryErr != nil && !errors.Is(retryErr, ErrLeaseLost) {
				p.logger.Error("release job for retry", "job_id", job.ID, "error", retryErr)
			}
		} else if err != nil {
			p.logger.Error("investigation failed", "investigation_id", job.InvestigationID, "job_id", job.ID, "error", err)
			if failErr := p.queue.Fail(context.WithoutCancel(ctx), job, err.Error()); failErr != nil && !errors.Is(failErr, ErrLeaseLost) {
				p.logger.Error("mark job failed", "job_id", job.ID, "error", failErr)
			}
		} else if err := p.queue.Complete(ctx, job); err != nil {
			p.logger.Error("complete job", "job_id", job.ID, "error", err)
		}
		timer.Reset(0)
	}
}

func (p *Pool) runJob(ctx context.Context, job Job) error {
	jobCtx, cancel := context.WithCancel(WithLease(ctx, job))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.handler.Run(jobCtx, job.InvestigationID)
	}()
	interval := min(p.lease/3, time.Second)
	if interval <= 0 {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			cancel()
			<-done
			return ctx.Err()
		case <-ticker.C:
			if err := p.queue.Renew(ctx, job, p.lease); err != nil {
				cancel()
				<-done
				return fmt.Errorf("renew lease: %w", err)
			}
		}
	}
}

type leaseContextKey struct{}

func WithLease(ctx context.Context, job Job) context.Context {
	return context.WithValue(ctx, leaseContextKey{}, job)
}

func LeaseFromContext(ctx context.Context) (Job, bool) {
	job, ok := ctx.Value(leaseContextKey{}).(Job)
	return job, ok
}
