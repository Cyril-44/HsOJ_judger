package stream

import (
	"context"
	"errors"

	"github.com/redis/go-redis/v9"
)

const TerminatedJobsKey = "oj:judge:terminated"

var errTerminationClientRequired = errors.New("termination lookup Redis client is required")

// TerminationLookup reads the durable set written by the API for administrative
// job termination. Workers never mutate this set.
type TerminationLookup struct {
	Client *redis.Client
}

func (l TerminationLookup) Terminated(ctx context.Context, jobID string) (bool, error) {
	if l.Client == nil {
		return false, errTerminationClientRequired
	}
	return l.Client.SIsMember(ctx, TerminatedJobsKey, jobID).Result()
}
