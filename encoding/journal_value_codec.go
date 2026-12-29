package encoding

import "context"

// JournalValueCodec transforms the bytes of journal values, for example to encrypt them before they reach Restate.
// It applies to handler inputs and outputs, state, call parameters and results, Run results, awakeables, signals and
// promises, but not to failures, headers or keys. Implementations must be safe for concurrent use.
//
// If Encode is not deterministic, replaying a ResolveSignal call currently fails with a journal mismatch.
//
// Note: This API is in preview and subject to changes.
type JournalValueCodec interface {
	// Encode transforms a serialized value, which may be empty. In a handler, errors are retried.
	Encode(ctx context.Context, data []byte) ([]byte, error)
	// Decode reverts Encode. In a handler, errors are retried, except for the handler input, where they are
	// terminal unless a RetryableError is returned.
	Decode(ctx context.Context, data []byte) ([]byte, error)
}
