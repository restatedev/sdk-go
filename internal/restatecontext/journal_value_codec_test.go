package restatecontext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/restatedev/sdk-go/encoding"
	restateerrors "github.com/restatedev/sdk-go/internal/errors"
	"github.com/restatedev/sdk-go/internal/statemachine"
	"github.com/stretchr/testify/require"
)

const secret = "s3cr3t"

// stubFunc replaces an encoding or serialization step.
type stubFunc func() ([]byte, error)

func returns(data string, err error) stubFunc {
	return func() ([]byte, error) { return []byte(data), err }
}

func panics(v any) stubFunc { return func() ([]byte, error) { panic(v) } }

func (f stubFunc) MarshalJSON() ([]byte, error) { return f() }
func (f stubFunc) UnmarshalJSON(_ []byte) error { _, err := f(); return err }

// stubCodec returns values unchanged where no function is set.
type stubCodec struct{ encode, decode stubFunc }

func (c stubCodec) Encode(_ context.Context, data []byte) ([]byte, error) {
	if c.encode == nil {
		return data, nil
	}
	return c.encode()
}

func (c stubCodec) Decode(_ context.Context, data []byte) ([]byte, error) {
	if c.decode == nil {
		return data, nil
	}
	return c.decode()
}

// echoHandler returns its raw input.
type echoHandler struct {
	Handler
	input any
}

func (h echoHandler) InputPayload() *encoding.InputPayload {
	return encoding.InputPayloadFor(encoding.JSONCodec, h.input)
}
func (h echoHandler) Call(_ Context, request []byte) ([]byte, error) { return request, nil }

// codecContext also returns the logs written to the context.
func codecContext(inner context.Context, codec encoding.JournalValueCodec, body string) (*ctx, *bytes.Buffer) {
	logs := &bytes.Buffer{}
	return &ctx{
		Context:           inner,
		journalValueCodec: codec,
		internalLogger:    slog.New(slog.NewTextHandler(logs, nil)),
		request:           Request{Body: []byte(body)},
	}, logs
}

func TestCallHandlerWithCodec(t *testing.T) {
	aborted, cancel := context.WithCancel(t.Context())
	cancel()
	failure := errors.New(secret)
	terminal := restateerrors.NewTerminalError(secret)
	const succeeds, isRetried, isRetriedRedacted, isRejected = "succeeds", "is retried", "is retried without its cause", "is rejected"

	for _, test := range []struct {
		name    string
		codec   stubCodec
		noInput bool
		body    string
		ctx     context.Context
		want    string
		output  string
	}{
		{name: "decoded input", codec: stubCodec{decode: returns("decoded", nil)}, body: "x", want: succeeds, output: "decoded"},
		{name: "encoded output", codec: stubCodec{encode: returns("encoded", nil)}, body: "x", want: succeeds, output: "encoded"},
		{name: "empty body without input", codec: stubCodec{decode: returns("", failure)}, noInput: true, want: succeeds},
		{name: "encoded body without input", codec: stubCodec{decode: returns("decoded", nil)}, noInput: true, body: "x", want: succeeds, output: "decoded"},
		{name: "empty body with input", codec: stubCodec{decode: returns("", failure)}, want: isRejected},
		{name: "decode error", codec: stubCodec{decode: returns("", failure)}, body: "x", want: isRejected},
		{name: "decode panic", codec: stubCodec{decode: panics(secret)}, body: "x", want: isRejected},
		{name: "retryable decode error", codec: stubCodec{decode: returns("", restateerrors.NewRetryableError(terminal))}, body: "x", want: isRetried},
		{name: "decode error of an aborted attempt", codec: stubCodec{decode: returns("", failure)}, body: "x", ctx: aborted, want: isRetried},
		{name: "terminal encode error", codec: stubCodec{encode: returns("", terminal)}, body: "x", want: isRetried},
		{name: "encode panic", codec: stubCodec{encode: panics(secret)}, body: "x", want: isRetriedRedacted},
	} {
		t.Run(test.name+" "+test.want, func(t *testing.T) {
			if test.ctx == nil {
				test.ctx = t.Context()
			}
			handler := echoHandler{input: ""}
			if test.noInput {
				handler.input = encoding.Void{}
			}
			c, logs := codecContext(test.ctx, test.codec, test.body)
			output, err := callHandler(c, handler)

			switch test.want {
			case succeeds:
				require.NoError(t, err)
				require.Equal(t, test.output, string(output))
			case isRetried:
				require.Error(t, err)
				require.False(t, restateerrors.IsTerminalError(err))
			case isRetriedRedacted:
				require.Error(t, err)
				require.False(t, restateerrors.IsTerminalError(err))
				require.NotContains(t, err.Error(), secret)
				require.Contains(t, logs.String(), secret)
			case isRejected:
				rejection := restateerrors.AsTerminalError(err)
				require.NotNil(t, rejection)
				require.EqualValues(t, http.StatusBadRequest, rejection.Code())
				require.NotContains(t, rejection.Message(), secret)
				require.Contains(t, logs.String(), secret)
			}
		})
	}
}

func TestSerdeFailuresAreOnlyLoggedWithCodec(t *testing.T) {
	steps := map[string]func(c *ctx, v any) error{
		"unmarshal value": func(c *ctx, v any) error { return c.unmarshalValue(encoding.JSONCodec, []byte("1"), v) },
		"unmarshal input": func(c *ctx, v any) error { return UnmarshalInput(c, encoding.JSONCodec, []byte("1"), v) },
		"marshal value":   func(c *ctx, v any) error { _, err := c.marshalValue(encoding.JSONCodec, v); return err },
		"marshal output":  func(c *ctx, v any) error { _, err := MarshalOutput(c, encoding.JSONCodec, v); return err },
		"marshal run":     func(c *ctx, v any) error { _, err := c.marshalRunOutput(encoding.JSONCodec, v); return err },
	}
	for failure, value := range map[string]stubFunc{"error": returns("", errors.New(secret)), "panic": panics(secret)} {
		for step, run := range steps {
			t.Run(step+" "+failure, func(t *testing.T) {
				plain, logs := codecContext(t.Context(), nil, "")
				require.ErrorContains(t, recovered(func() error { return run(plain, &value) }), secret)
				require.Empty(t, logs.String())

				encrypted, logs := codecContext(t.Context(), stubCodec{}, "")
				err := recovered(func() error { return run(encrypted, &value) })
				require.Error(t, err)
				require.NotContains(t, err.Error(), secret)
				require.NotContains(t, err.Error(), "goroutine", "stack traces contain arguments")
				require.Contains(t, logs.String(), secret)
			})
		}
	}
}

// recovered returns the error or the panic of fn.
func recovered(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return fn()
}

func TestSerdeFailuresKeepTheirKindWithCodec(t *testing.T) {
	c, _ := codecContext(t.Context(), stubCodec{}, "")

	_, err := MarshalOutput(c, encoding.JSONCodec, returns("", restateerrors.NewTerminalError(secret, restateerrors.WithCode(http.StatusConflict))))
	require.EqualValues(t, http.StatusConflict, restateerrors.AsTerminalError(err).Code())
	require.NotContains(t, err.Error(), secret)

	err = UnmarshalInput(c, encoding.JSONCodec, []byte("x"), new(json.Number))
	require.EqualValues(t, http.StatusBadRequest, restateerrors.AsTerminalError(err).Code())

	suspension := &statemachine.SuspensionError{}
	require.PanicsWithValue(t, suspension, func() { _, _ = c.marshalValue(encoding.JSONCodec, panics(suspension)) })
}

func TestStackTracesAreOmittedWithCodec(t *testing.T) {
	run := func(codec encoding.JournalValueCodec) string {
		c, logs := codecContext(t.Context(), codec, "")
		_, err := c.runWrapPanic(func(RunContext) (any, error) { panic("message") })(nil)
		require.ErrorContains(t, err, "message")
		require.NotContains(t, logs.String(), "goroutine")
		return err.Error()
	}
	require.Contains(t, run(nil), "goroutine")
	require.NotContains(t, run(stubCodec{}), "goroutine")
}
