package restatecontext

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/restatedev/sdk-go/encoding"
	"github.com/restatedev/sdk-go/internal/errors"
	"github.com/restatedev/sdk-go/internal/log"
	"github.com/restatedev/sdk-go/internal/statemachine"
)

// Failures sent to Restate are stored in plaintext. When a journal value codec is set, the details that can quote a
// value without the user having written them to an error are only logged, and replaced with this.
const seeLogs = "omitted as a journal value codec is set, see the service logs"

var errRedactedPanic = fmt.Errorf("panic while serializing or deserializing a value: cause %s", seeLogs)

func (restateCtx *ctx) encodeValue(data []byte) (_ []byte, err error) {
	if restateCtx.journalValueCodec == nil {
		return data, nil
	}
	defer restateCtx.recoverCodecPanic(&err)
	return restateCtx.journalValueCodec.Encode(restateCtx, data)
}

func (restateCtx *ctx) decodeValue(data []byte) (_ []byte, err error) {
	if restateCtx.journalValueCodec == nil {
		return data, nil
	}
	defer restateCtx.recoverCodecPanic(&err)
	return restateCtx.journalValueCodec.Decode(restateCtx, data)
}

// recoverCodecPanic must be deferred. It turns a panic of the journal value codec into an error.
func (restateCtx *ctx) recoverCodecPanic(err *error) {
	if recovered := recover(); recovered != nil {
		restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelError, "Journal value codec panicked", slog.Any("err", recovered))
		*err = fmt.Errorf("journal value codec panicked: cause %s", seeLogs)
	}
}

func (restateCtx *ctx) decodeInput(handler Handler) ([]byte, error) {
	input := restateCtx.request.Body
	if restateCtx.journalValueCodec == nil {
		return input, nil
	}
	// Clients without a codec, and SDKs that don't encode empty inputs, invoke handlers taking no input with an
	// empty body. There is nothing to decode.
	if len(input) == 0 && TakesNoInput(handler.InputPayload()) {
		return input, nil
	}

	decoded, err := restateCtx.decodeValue(input)
	if err == nil {
		return decoded, nil
	}
	const message = "failed to decode input using journal value codec"
	if restateCtx.Err() != nil || errors.IsRetryableError(err) {
		// Either the attempt was aborted while decoding, or the codec asked to retry: this says nothing about the
		// input. Don't wrap err, as it must not fail the invocation even if there is a TerminalError in its chain.
		return nil, fmt.Errorf("%s: %v", message, err)
	}
	restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelError, "Failed to decode input using journal value codec", log.Error(err))
	return nil, errors.NewTerminalError(message+": cause "+seeLogs, errors.WithCode(http.StatusBadRequest))
}

func (restateCtx *ctx) encodeOutput(output []byte) ([]byte, error) {
	encoded, err := restateCtx.encodeValue(output)
	if err != nil {
		// Don't wrap err: a TerminalError would complete the invocation and lose its output.
		return nil, fmt.Errorf("failed to encode output using journal value codec: %v", err)
	}
	return encoded, nil
}

// marshalValue serializes v, then encodes it.
func (restateCtx *ctx) marshalValue(codec encoding.Codec, v any) ([]byte, error) {
	data, err := restateCtx.marshal(codec, v)
	if err != nil {
		return nil, err
	}
	data, err = restateCtx.encodeValue(data)
	if err != nil {
		return nil, fmt.Errorf("journal value codec failed to encode: %w", err)
	}
	return data, nil
}

// unmarshalValue decodes data, then deserializes it into v.
func (restateCtx *ctx) unmarshalValue(codec encoding.Codec, data []byte, v any) error {
	data, err := restateCtx.decodeValue(data)
	if err != nil {
		return fmt.Errorf("journal value codec failed to decode: %w", err)
	}
	return restateCtx.unmarshal(codec, data, v)
}

// UnmarshalInput deserializes a handler input, which was already decoded by the journal value codec. It returns a
// terminal error if that fails.
func UnmarshalInput(restateCtx Context, codec encoding.Codec, data []byte, v any) error {
	c, _ := restateCtx.(*ctx) // nil for mocks, which have no journal value codec
	if err := c.unmarshal(codec, data, v); err != nil {
		return errors.NewTerminalError(fmt.Sprintf("request could not be decoded into handler input type: %v", err), errors.WithCode(http.StatusBadRequest))
	}
	return nil
}

// MarshalOutput serializes a handler output, without applying the journal value codec. Failures aren't terminal, as
// they are hot-fixable by changing the return type.
func MarshalOutput(restateCtx Context, codec encoding.Codec, v any) ([]byte, error) {
	c, _ := restateCtx.(*ctx) // nil for mocks, which have no journal value codec
	data, err := c.marshal(codec, v)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize output: %w", err)
	}
	return data, nil
}

// marshal serializes v, redacting errors and panics if a journal value codec is set.
func (restateCtx *ctx) marshal(codec encoding.Codec, v any) ([]byte, error) {
	if restateCtx == nil || restateCtx.journalValueCodec == nil {
		return encoding.Marshal(codec, v)
	}
	defer restateCtx.redactSerdePanic("Panic while serializing a value")
	data, err := encoding.Marshal(codec, v)
	return data, restateCtx.redactSerdeError("Failed to serialize a value", err)
}

// unmarshal deserializes data into v, redacting errors and panics if a journal value codec is set.
func (restateCtx *ctx) unmarshal(codec encoding.Codec, data []byte, v any) error {
	if restateCtx == nil || restateCtx.journalValueCodec == nil {
		return encoding.Unmarshal(codec, data, v)
	}
	defer restateCtx.redactSerdePanic("Panic while deserializing a value")
	return restateCtx.redactSerdeError("Failed to deserialize a value", encoding.Unmarshal(codec, data, v))
}

// redactSerdeError logs err and replaces it with a generic one, that is terminal if err is.
func (restateCtx *ctx) redactSerdeError(logMessage string, err error) error {
	if err == nil {
		return nil
	}
	restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelError, logMessage, log.Error(err))
	if terminal := errors.AsTerminalError(err); terminal != nil {
		return errors.NewTerminalError("cause "+seeLogs, errors.WithCode(terminal.Code()))
	}
	return fmt.Errorf("cause %s", seeLogs)
}

// redactSerdePanic must be deferred. It logs a panic, then panics again with errRedactedPanic.
func (restateCtx *ctx) redactSerdePanic(logMessage string) {
	switch recovered := recover().(type) {
	case nil:
	case *statemachine.SuspensionError, statemachine.SuspensionError:
		// Not a failure
		panic(recovered)
	default:
		restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelError, logMessage, slog.Any("err", recovered))
		panic(errRedactedPanic)
	}
}

// stackForRestate returns the current stack trace to send to Restate along with a failure. Go stack traces contain
// function arguments, so it is omitted if a journal value codec is set.
func (restateCtx *ctx) stackForRestate() string {
	if restateCtx.journalValueCodec != nil {
		return "omitted as a journal value codec is set"
	}
	return string(debug.Stack())
}
