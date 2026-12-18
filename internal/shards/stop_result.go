package shards

import (
	"errors"

	"dont/shared"
)

// StopRejected marks only pre-dispatch failures. An error after the game
// command or a container fallback was attempted cannot prove non-delivery.
func StopRejected(err error) error {
	if err == nil {
		return nil
	}
	return &shared.ShardStopRejection{Err: err}
}

func IsStopRejected(err error) bool {
	var rejection *shared.ShardStopRejection
	return errors.As(err, &rejection)
}
