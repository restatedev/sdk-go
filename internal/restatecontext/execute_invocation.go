package restatecontext

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/restatedev/sdk-go/encoding"
	"github.com/restatedev/sdk-go/internal/errors"
	pbinternal "github.com/restatedev/sdk-go/internal/generated"
	"github.com/restatedev/sdk-go/internal/log"
	"github.com/restatedev/sdk-go/internal/statemachine"
)

func ExecuteInvocation(ctx context.Context, logger *slog.Logger, stateMachine *statemachine.StateMachine, stream io.ReadWriter, handler Handler, dropReplayLogs bool, logHandler slog.Handler, attemptHeaders map[string][]string, journalValueCodec encoding.JournalValueCodec) error {
	// Let's read the input entry
	invocationInput, err := stateMachine.SysInput(ctx)
	if err != nil {
		logger.WarnContext(ctx, "Error when reading invocation input", log.Error(err))
		if err = takeOutputAndWriteOut(ctx, stateMachine, stream); err != nil {
			logger.WarnContext(ctx, "Error when consuming output", log.Error(err))
		}

		return err
	}

	// Instantiate the restate context
	restateCtx := newContext(ctx, stateMachine, invocationInput, stream, attemptHeaders, dropReplayLogs, logHandler, journalValueCodec)

	// Invoke the handler
	invoke(restateCtx, handler, logger)
	return nil
}

func invoke(restateCtx *ctx, handler Handler, logger *slog.Logger) {
	// Run read loop on a goroutine
	go func(restateCtx *ctx, logger *slog.Logger) { restateCtx.readInputLoop(logger) }(restateCtx, logger)

	defer func() {
		// recover will return a non-nil object
		// if there was a panic
		//
		recovered := recover()

		switch typ := recovered.(type) {
		case nil:
			// nothing to do, just exit
			break
		case *statemachine.SuspensionError:
			restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelInfo, "Suspending invocation")
		case statemachine.SuspensionError:
			restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelInfo, "Suspending invocation")
		default:
			restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelError, "Invocation panicked, returning error to Restate", slog.Any("err", typ))

			if err := restateCtx.stateMachine.NotifyError(restateCtx, fmt.Sprint(typ), string(debug.Stack())); err != nil {
				restateCtx.internalLogger.WarnContext(restateCtx, "Error when notifying error to state restateContext", log.Error(err))
			}
		}

		// Consume remaining state machine output
		if err := takeOutputAndWriteOut(restateCtx, restateCtx.stateMachine, restateCtx.stream); err != nil {
			restateCtx.internalLogger.WarnContext(restateCtx, "Error when consuming output", log.Error(err))
		}
	}()

	restateCtx.internalLogger.InfoContext(restateCtx, "Handling invocation")

	var bytes []byte
	var err error
	bytes, err = callHandler(restateCtx, handler)

	if err != nil && errors.IsTerminalError(err) {
		restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelWarn, "Invocation returned a terminal failure", log.Error(err))

		outputParameters := pbinternal.VmSysWriteOutputParameters{}
		outputParameters.SetFailure(newFailureFromError(err))
		outputParameters.SetUnstableSerialization(
			encoding.IsNonDeterministicSerialization(handler.GetOptions().OutputCodec),
		)
		if err := restateCtx.stateMachine.SysWriteOutput(restateCtx, &outputParameters); err != nil {
			// This is handled by the panic catcher above
			panic(err)
		}
	} else if err != nil {
		restateCtx.internalLogger.LogAttrs(restateCtx, slog.LevelWarn, "Invocation returned a non-terminal failure", log.Error(err))

		// This is handled by the panic catcher above
		panic(err)
	} else {
		restateCtx.internalLogger.InfoContext(restateCtx, "Invocation completed successfully")

		outputParameters := pbinternal.VmSysWriteOutputParameters{}
		outputParameters.SetSuccess(bytes)
		outputParameters.SetUnstableSerialization(
			encoding.IsNonDeterministicSerialization(handler.GetOptions().OutputCodec),
		)
		if err := restateCtx.stateMachine.SysWriteOutput(restateCtx, &outputParameters); err != nil {
			// This is handled by the panic catcher above
			panic(err)
		}
	}

	// Sys_end the state restateContext
	if err := restateCtx.stateMachine.SysEnd(restateCtx); err != nil {
		// This is handled by the panic catcher above
		panic(err)
	}
}

// callHandler invokes the handler, passing the input and the output through the journal value codec.
func callHandler(restateCtx *ctx, handler Handler) ([]byte, error) {
	input, err := restateCtx.decodeValue(restateCtx.request.Body)
	if err != nil {
		if restateCtx.Err() != nil {
			// The attempt was aborted while decoding, this says nothing about the input.
			return nil, err
		}
		return nil, errors.NewTerminalError(fmt.Sprintf("Failed to decode input using journal value codec: %v", err), errors.WithCode(http.StatusBadRequest))
	}

	output, err := handler.Call(restateCtx, input)
	if err != nil {
		return nil, err
	}

	output, err = restateCtx.encodeValue(output)
	if err != nil {
		return nil, fmt.Errorf("failed to encode output: %w", err)
	}
	return output, nil
}
