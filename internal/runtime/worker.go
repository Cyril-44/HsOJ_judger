package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/observability"
	"github.com/cyril/HsOJ_judger/internal/stream"
)

var ErrPublisherRequired = errors.New("result publisher is required")

type Reclaimer interface {
	Reclaim(ctx context.Context) ([]stream.Message, error)
}

type LeaseConsumer interface {
	Renew(context.Context, stream.Message) error
	LeaseInterval() time.Duration
	Lease(stream.Message) stream.JobLease
}

type LeasedPublisher interface {
	PublishLeasedResultOnce(context.Context, string, judge.JobResult, stream.JobLease) (string, error)
}

type OncePublisher interface {
	PublishResultOnce(ctx context.Context, identity string, result judge.JobResult) (string, error)
}

type DeadLetterPublisher interface {
	PublishDeadLetter(ctx context.Context, reason string, message stream.Message) error
}

type Worker struct {
	Consumer       stream.Consumer
	Publisher      stream.ResultPublisher
	DeadLetter     DeadLetterPublisher
	Service        JudgeService
	Logger         observability.Logger
	Metrics        *observability.Metrics
	PublishRetries int
	ReclaimEvery   time.Duration
	MetricsEvery   time.Duration
}

func (w *Worker) Run(ctx context.Context) error {
	if w.Consumer == nil {
		return errors.New("consumer is required")
	}
	if w.Publisher == nil {
		return ErrPublisherRequired
	}
	w.defaults()
	reclaimTimer := time.NewTicker(w.ReclaimEvery)
	defer reclaimTimer.Stop()
	metricsTimer := time.NewTicker(w.MetricsEvery)
	defer metricsTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-reclaimTimer.C:
			if err := w.reclaim(ctx); err != nil {
				w.Logger.Error("stream reclaim failed", "error", err)
			}
		case <-metricsTimer.C:
			w.Logger.Info("worker metrics", "snapshot", w.Metrics.Snapshot())
		default:
		}
		message, err := w.Consumer.Receive(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, stream.ErrClosed) {
				return nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return err
		}
		if err := w.Process(ctx, message); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			w.Logger.Error("job not acknowledged", "message_id", message.ID, "error", err)
		}
	}
}

func (w *Worker) defaults() {
	if w.Logger == nil {
		w.Logger = observability.StdLogger{Logger: log.Default()}
	}
	if w.Metrics == nil {
		w.Metrics = &observability.Metrics{}
	}
	if w.PublishRetries <= 0 {
		w.PublishRetries = 3
	}
	if w.ReclaimEvery <= 0 {
		w.ReclaimEvery = 30 * time.Second
	}
	if w.MetricsEvery <= 0 {
		w.MetricsEvery = 5 * time.Minute
	}
}

// Process parses, executes, publishes one final result, and only then ACKs the
// input message. A malformed message is ACKed only after a dead-letter entry.
func (w *Worker) Process(ctx context.Context, message stream.Message) error {
	w.defaults()
	if lease, ok := w.Consumer.(LeaseConsumer); ok {
		if err := lease.Renew(ctx, message); err != nil {
			return err
		}
		leaseCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		ctx = leaseCtx
		interval := lease.LeaseInterval()
		if interval <= 0 {
			interval = time.Second
		}
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-leaseCtx.Done():
					return
				case <-ticker.C:
					if err := lease.Renew(leaseCtx, message); err != nil {
						cancel(err)
						return
					}
				}
			}
		}()
	}
	started := time.Now()
	job, err := stream.ParseJob(message)
	if err != nil {
		if w.DeadLetter == nil {
			return fmt.Errorf("malformed message and dead-letter publisher unavailable: %w", err)
		}
		reason := "malformed job: " + err.Error()
		if err := w.publishDeadLetter(ctx, "invalid judge.job envelope", message); err != nil {
			return fmt.Errorf("dead-letter publish failed: %w", err)
		}
		// Answer the API with a terminal unknown-error result when the
		// payload carries enough identity; the dead letter stays for triage.
		if err := w.publishUnknownError(ctx, message, reason); err != nil {
			return err
		}
		if err := w.Consumer.Ack(ctx, message); err != nil {
			return fmt.Errorf("dead-letter ack failed: %w", err)
		}
		w.Metrics.DeadLettered.Add(1)
		w.Metrics.SystemErrors.Add(1)
		w.Logger.Error("malformed job moved to dead letter", "message_id", message.ID)
		return nil
	}
	if err := job.Validate(); err != nil && !job.CanProduceResult() {
		if err := w.deadLetter(ctx, "invalid judge.job payload", message); err != nil {
			return err
		}
		w.Metrics.DeadLettered.Add(1)
		w.Metrics.SystemErrors.Add(1)
		w.Logger.Error("invalid job moved to dead letter", "message_id", message.ID)
		return nil
	}

	result := w.Service.Judge(ctx, job)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err := w.publishResult(ctx, message, job, result); err != nil {
		w.Metrics.PublishFails.Add(1)
		return fmt.Errorf("result publish failed: %w", err)
	}
	if err := w.Consumer.Ack(ctx, message); err != nil {
		return fmt.Errorf("ack failed: %w", err)
	}
	w.Metrics.Jobs.Add(1)
	switch result.Verdict {
	case judge.VerdictAccepted:
		w.Metrics.Accepted.Add(1)
	case judge.VerdictCompileError:
		w.Metrics.CompileErr.Add(1)
	case judge.VerdictSystemError:
		w.Metrics.SystemErrors.Add(1)
	case judge.VerdictWrongAnswer:
		w.Metrics.WrongAnswers.Add(1)
	case judge.VerdictTimeLimit:
		w.Metrics.TimeLimits.Add(1)
	case judge.VerdictMemoryLimit:
		w.Metrics.MemoryLimits.Add(1)
	case judge.VerdictOutputLimit:
		w.Metrics.OutputLimits.Add(1)
	case judge.VerdictRuntimeError:
		w.Metrics.RuntimeErrors.Add(1)
	}
	w.Logger.Info("job complete", "job_id", job.JobID, "run_id", job.RunID,
		"attempt", job.Attempt, "verdict", result.Verdict, "score", result.Score,
		"elapsed_ms", time.Since(started).Milliseconds())
	return nil
}

func (w *Worker) deadLetter(ctx context.Context, reason string, message stream.Message) error {
	if w.DeadLetter == nil {
		return fmt.Errorf("dead-letter publisher unavailable for %q", reason)
	}
	if err := w.publishDeadLetter(ctx, reason, message); err != nil {
		return fmt.Errorf("dead-letter publish failed: %w", err)
	}
	if err := w.Consumer.Ack(ctx, message); err != nil {
		return fmt.Errorf("dead-letter ack failed: %w", err)
	}
	return nil
}

func (w *Worker) publishResult(ctx context.Context, message stream.Message, job judge.Job, result judge.JobResult) error {
	if err := result.Validate(); err != nil {
		return fmt.Errorf("result validation: %w", err)
	}
	identity := strings.Join([]string{job.JobID, job.RunID, fmt.Sprint(job.Attempt)}, ":")
	var last error
	for attempt := 0; attempt < w.PublishRetries; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if consumer, ok := w.Consumer.(LeaseConsumer); ok {
			if publisher, ok := w.Publisher.(LeasedPublisher); ok {
				if _, err := publisher.PublishLeasedResultOnce(ctx, identity, result, consumer.Lease(message)); err == nil {
					return nil
				} else {
					last = err
				}
				continue
			}
		}
		if once, ok := w.Publisher.(OncePublisher); ok {
			if _, err := once.PublishResultOnce(ctx, identity, result); err == nil {
				return nil
			} else {
				last = err
			}
			continue
		}
		if err := w.Publisher.PublishResult(ctx, judge.MessageTypeJobResult, result); err == nil {
			return nil
		} else {
			last = err
		}
	}
	if last == nil {
		last = errors.New("result was not published")
	}
	return last
}

// publishUnknownError durably publishes a terminal "uke" result when a
// malformed message carries usable identity. Publication failure leaves the
// input pending; messages without identity retain their dead-letter record.
func (w *Worker) publishUnknownError(ctx context.Context, message stream.Message, reason string) error {
	identity := stream.ParseJobIdentity(message.Body)
	if !identity.Valid() {
		return nil
	}
	now := time.Now()
	result := judge.JobResult{
		JobID: identity.JobID, RunID: identity.RunID, Attempt: identity.Attempt,
		Verdict: judge.VerdictUnknownError, Message: truncateReason(reason),
		StartedAt: now, FinishedAt: now,
	}
	if err := result.Validate(); err != nil {
		w.Logger.Error("unknown-error result rejected", "error", err)
		return nil
	}
	return w.publishResult(ctx, message, judge.Job{JobID: identity.JobID, RunID: identity.RunID, Attempt: identity.Attempt}, result)
}

func truncateReason(reason string) string {
	if len(reason) > 4096 {
		return reason[:4096]
	}
	return reason
}

func (w *Worker) publishDeadLetter(ctx context.Context, reason string, message stream.Message) error {
	for attempt := 0; attempt < w.PublishRetries; attempt++ {
		if err := w.DeadLetter.PublishDeadLetter(ctx, reason, message); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
		}
	}
	return errors.New("dead-letter publish retries exhausted")
}

func (w *Worker) reclaim(ctx context.Context) error {
	reclaimer, ok := w.Consumer.(Reclaimer)
	if !ok {
		return nil
	}
	messages, err := reclaimer.Reclaim(ctx)
	if err != nil {
		return err
	}
	for _, message := range messages {
		w.Metrics.Reclaimed.Add(1)
		if err := w.Process(ctx, message); err != nil {
			return err
		}
	}
	return nil
}
