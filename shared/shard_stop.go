package shared

// ShardStopRejection preserves the underlying local control error. Only its
// presence is carried across the wire, via ShardOperationResult.StopRejected.
type ShardStopRejection struct{ Err error }

func (e *ShardStopRejection) Error() string { return e.Err.Error() }
func (e *ShardStopRejection) Unwrap() error { return e.Err }
