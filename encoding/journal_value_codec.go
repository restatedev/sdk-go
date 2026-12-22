package encoding

import "context"

// JournalValueCodec transforms values after they are serialized and before they are sent to Restate, and
// applies the inverse transformation when they are read back. Its main use is client-side encryption, so
// that Restate only ever stores ciphertext.
//
// Unlike [Codec], which is selected per type or per operation, a single JournalValueCodec applies to a whole
// server (see WithJournalValueCodec in the server package) or ingress client (see WithJournalValueCodec in
// the ingress package). Every service and client exchanging values must use compatible codecs.
//
// Values that are passed through the codec:
//   - Handler inputs and successful outputs
//   - Call and send parameters, and successful call and attach results
//   - Successful Run results
//   - State values
//   - Successful awakeable, signal and durable promise values
//
// Everything else is sent as is. In particular service and handler names, object and state keys, idempotency
// keys, headers and failure messages are NOT encoded, so they must not carry sensitive data.
//
// Implementations must be safe for concurrent use. Encode doesn't need to be deterministic: encrypting with a
// random nonce is fine. As a consequence, when a codec is set the SDK no longer detects payloads changing
// between attempts when checking for non-deterministic handlers.
//
// When enabling a codec on services that are already in use, values written beforehand are not encoded: this includes
// state, and the inputs of queued or delayed invocations. For the time of the migration, Decode must recognize these
// values and return them unchanged, otherwise such invocations fail terminally, and reading such state fails until
// Decode accepts it. Mark encoded values unambiguously, for example with a prefix, to tell the two apart. Stop
// accepting values that are not encoded once the migration is over, as until then Decode can't reject unencrypted input.
//
// Known limitation: the values sent with ResolveSignal are still compared on replay. With a non-deterministic
// codec, a handler that gets replayed past a ResolveSignal call fails with a journal mismatch error.
//
// Experimental: this interface may change in future releases.
type JournalValueCodec interface {
	// Encode transforms the serialized value data. It must handle empty data, and must not modify data.
	//
	// An error fails the current attempt, which Restate then retries.
	Encode(ctx context.Context, data []byte) ([]byte, error)

	// Decode is the inverse of Encode. It must not modify data.
	//
	// An error fails the current attempt, which Restate then retries. The exception is the handler input, where
	// an error terminally fails the invocation with status code 400. Implementations relying on remote services,
	// such as a KMS, should therefore retry transient errors before giving up.
	Decode(ctx context.Context, data []byte) ([]byte, error)
}
