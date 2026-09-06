package runtime

import (
	"context"
	"errors"
	"log"

	"github.com/cyril/HsOJ_judger/internal/observability"
	"github.com/cyril/HsOJ_judger/internal/stream"
)

type Worker struct {
	Consumer  stream.Consumer
	Publisher stream.ResultPublisher
	Service   Service
	Logger    observability.Logger
}

func (w Worker) Run(ctx context.Context) error {
	if w.Consumer == nil {
		return errors.New("consumer is required")
	}
	if w.Logger == nil {
		w.Logger = observability.StdLogger{Logger: log.Default()}
	}
	for {
		msg, err := w.Consumer.Receive(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, stream.ErrClosed) {
				return nil
			}
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			return err
		}
		j, err := stream.ParseJob(msg)
		if err != nil {
			w.Logger.Error("invalid job", "message_id", msg.ID, "error", err)
			_ = w.Consumer.Ack(ctx, msg)
			continue
		}
		res := w.Service.Judge(ctx, j)
		if w.Publisher != nil {
			if err := w.Publisher.PublishResult(ctx, "judge.job_result", res); err != nil {
				w.Logger.Error("result publish failed", "job_id", res.JobID, "error", err)
				continue
			}
		}
		w.Logger.Info("job complete", "job_id", res.JobID, "status", res.Status, "score", res.Score)
		if err := w.Consumer.Ack(ctx, msg); err != nil {
			return err
		}
	}
}
