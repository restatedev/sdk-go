package statemachine

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/restatedev/sdk-go/internal/errors"
	pbinternal "github.com/restatedev/sdk-go/internal/generated"
	loginternal "github.com/restatedev/sdk-go/internal/log"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"google.golang.org/protobuf/proto"
)

// -- WASM core initialization

//go:embed shared_core_golang_wasm_binding.wasm
var sharedCore []byte

var _sharedCoreMod wazero.CompiledModule
var _wazeroRuntime wazero.Runtime
var modPool sync.Pool

var coreTraceLogging = strings.ToLower(os.Getenv("CORE_TRACE_LOGGING_ENABLED"))

// getSharedCore builds the wazero runtime and compiles the shared core the first time a core is
// needed, rather than at package init, so programs that never run a handler don't pay for it.
var getSharedCore = sync.OnceValue(func() error {
	ctx := context.Background()

	_wazeroRuntime = wazero.NewRuntime(ctx)
	_, err := _wazeroRuntime.NewHostModuleBuilder("env").
		NewFunctionBuilder().WithFunc(wasmLogExport).Export("log").
		Instantiate(ctx)
	if err != nil {
		return fmt.Errorf("cannot instantiate the host module: %w", err)
	}

	_sharedCoreMod, err = _wazeroRuntime.CompileModule(ctx, sharedCore)
	if err != nil {
		return fmt.Errorf("cannot compile shared core WASM module: %w", err)
	}
	return nil
})

// -- Exported logging

const (
	abiLogLevelTrace uint32 = 0
	abiLogLevelDebug uint32 = 1
	abiLogLevelInfo  uint32 = 2
	abiLogLevelWarn  uint32 = 3
	abiLogLevelError uint32 = 4
)

func wasmLogExport(ctx context.Context, m api.Module, level, offset, byteCount uint32) {
	logger := getLogger(ctx)
	if logger == nil {
		logger = slog.Default()
	}
	switch level {
	case abiLogLevelTrace:
		// Access memory only if the log level is enabled
		buf, ok := m.Memory().Read(offset, byteCount)
		if !ok {
			panic(fmt.Sprintf("Memory.Read(%d, %d) out of range", offset, byteCount))
		}
		logger.Log(ctx, loginternal.LevelTrace, string(buf))
		break
	case abiLogLevelDebug:
		// Access memory only if the log level is enabled
		buf, ok := m.Memory().Read(offset, byteCount)
		if !ok {
			panic(fmt.Sprintf("Memory.Read(%d, %d) out of range", offset, byteCount))
		}
		logger.Debug(string(buf))
		break
	case abiLogLevelInfo:
		// Access memory only if the log level is enabled
		buf, ok := m.Memory().Read(offset, byteCount)
		if !ok {
			panic(fmt.Sprintf("Memory.Read(%d, %d) out of range", offset, byteCount))
		}
		logger.Info(string(buf))
		break
	case abiLogLevelWarn:
		// Access memory only if the log level is enabled
		buf, ok := m.Memory().Read(offset, byteCount)
		if !ok {
			panic(fmt.Sprintf("Memory.Read(%d, %d) out of range", offset, byteCount))
		}
		logger.Warn(string(buf))
		break
	case abiLogLevelError:
		// Access memory only if the log level is enabled
		buf, ok := m.Memory().Read(offset, byteCount)
		if !ok {
			panic(fmt.Sprintf("Memory.Read(%d, %d) out of range", offset, byteCount))
		}
		logger.Error(string(buf))
		break
	}
}

// -- Exposed API

type Core struct {
	mod api.Module

	// This is used to make sure the core is not concurrently accessed
	coreMutex sync.Mutex

	// Used to avoid allocating on each Call
	callStack []uint64

	allocate   api.Function
	deallocate api.Function

	vmNew                  api.Function
	vmGetResponseHead      api.Function
	vmNotifyInput          api.Function
	vmNotifyInputClosed    api.Function
	vmNotifyError          api.Function
	vmIsReadyToExecute     api.Function
	vmIsCompleted          api.Function
	vmIsProcessing         api.Function
	vmDoProgress           api.Function
	vmTakeNotification     api.Function
	vmTakeOutput           api.Function
	vmSysInput             api.Function
	vmSysStateGet          api.Function
	vmSysStateGetKeys      api.Function
	vmSysStateSet          api.Function
	vmSysStateClear        api.Function
	vmSysStateClearAll     api.Function
	vmSysSleep             api.Function
	vmSysAwakeable         api.Function
	vmSysCompleteAwakeable api.Function
	vmSysSignal            api.Function
	vmSysCompleteSignal    api.Function
	vmSysCall              api.Function
	vmSysSend              api.Function
	vmSysCancelInvocation  api.Function
	vmSysAttachInvocation  api.Function
	vmSysPromiseGet        api.Function
	vmSysPromisePeek       api.Function
	vmSysPromiseComplete   api.Function
	vmSysRun               api.Function
	vmProposeRunCompletion api.Function
	vmSysWriteOutput       api.Function
	vmSysEnd               api.Function
	vmFree                 api.Function
	parseConnectKey        api.Function
	parseIngressKey        api.Function
}

func NewCore(ctx context.Context) (*Core, error) {
	// Try to get pooled instance
	pooledInstance := modPool.Get()
	if pooledInstance != nil {
		return pooledInstance.(*Core), nil
	}

	if err := getSharedCore(); err != nil {
		return nil, err
	}

	instance, err := _wazeroRuntime.InstantiateModule(
		ctx,
		_sharedCoreMod,
		wazero.NewModuleConfig().
			WithStartFunctions().
			WithName(""))
	if err != nil {
		return nil, fmt.Errorf("cannot instantiate new core: %e", err)
	}

	// Init module, this sets up few things such as the panic handler
	logPreFiltering := abiLogLevelDebug
	if coreTraceLogging == "true" {
		logPreFiltering = abiLogLevelTrace
	}
	_, err = instance.ExportedFunction("init").Call(ctx, uint64(logPreFiltering))
	if err != nil {
		return nil, fmt.Errorf("cannot instantiate new core: %e", err)
	}

	core := &Core{
		mod:                    instance,
		callStack:              make([]uint64, 4),
		allocate:               instance.ExportedFunction("allocate"),
		deallocate:             instance.ExportedFunction("deallocate"),
		vmNew:                  instance.ExportedFunction("vm_new"),
		vmGetResponseHead:      instance.ExportedFunction("vm_get_response_head"),
		vmNotifyInput:          instance.ExportedFunction("vm_notify_input"),
		vmNotifyInputClosed:    instance.ExportedFunction("vm_notify_input_closed"),
		vmNotifyError:          instance.ExportedFunction("vm_notify_error"),
		vmIsReadyToExecute:     instance.ExportedFunction("vm_is_ready_to_execute"),
		vmIsCompleted:          instance.ExportedFunction("vm_is_completed"),
		vmIsProcessing:         instance.ExportedFunction("vm_is_processing"),
		vmDoProgress:           instance.ExportedFunction("vm_do_progress"),
		vmTakeNotification:     instance.ExportedFunction("vm_take_notification"),
		vmTakeOutput:           instance.ExportedFunction("vm_take_output"),
		vmSysInput:             instance.ExportedFunction("vm_sys_input"),
		vmSysStateGet:          instance.ExportedFunction("vm_sys_state_get"),
		vmSysStateGetKeys:      instance.ExportedFunction("vm_sys_state_get_keys"),
		vmSysStateSet:          instance.ExportedFunction("vm_sys_state_set"),
		vmSysStateClear:        instance.ExportedFunction("vm_sys_state_clear"),
		vmSysStateClearAll:     instance.ExportedFunction("vm_sys_state_clear_all"),
		vmSysSleep:             instance.ExportedFunction("vm_sys_sleep"),
		vmSysAwakeable:         instance.ExportedFunction("vm_sys_awakeable"),
		vmSysCompleteAwakeable: instance.ExportedFunction("vm_sys_complete_awakeable"),
		vmSysSignal:            instance.ExportedFunction("vm_sys_signal"),
		vmSysCompleteSignal:    instance.ExportedFunction("vm_sys_complete_signal"),
		vmSysCall:              instance.ExportedFunction("vm_sys_call"),
		vmSysSend:              instance.ExportedFunction("vm_sys_send"),
		vmSysCancelInvocation:  instance.ExportedFunction("vm_sys_cancel_invocation"),
		vmSysAttachInvocation:  instance.ExportedFunction("vm_sys_attach_invocation"),
		vmSysPromiseGet:        instance.ExportedFunction("vm_sys_promise_get"),
		vmSysPromisePeek:       instance.ExportedFunction("vm_sys_promise_peek"),
		vmSysPromiseComplete:   instance.ExportedFunction("vm_sys_promise_complete"),
		vmSysRun:               instance.ExportedFunction("vm_sys_run"),
		vmProposeRunCompletion: instance.ExportedFunction("vm_propose_run_completion"),
		vmSysWriteOutput:       instance.ExportedFunction("vm_sys_write_output"),
		vmSysEnd:               instance.ExportedFunction("vm_sys_end"),
		vmFree:                 instance.ExportedFunction("vm_free"),
		parseConnectKey:        instance.ExportedFunction("parse_connect_key"),
		parseIngressKey:        instance.ExportedFunction("parse_ingress_key"),
	}

	// Adds a finalizer to `core` to correctly close the WASM module, deallocating its memory.
	// This gets invoked when the Pool decides to deallocate some of its entries.
	runtime.AddCleanup(core, func(instance api.Module) {
		instance.Close(context.Background())
	}, instance)

	return core, nil
}

func (core *Core) Close(ctx context.Context) error {
	modPool.Put(core)
	return nil
}

type concurrentContextUseError struct{}

func (c concurrentContextUseError) Error() string {
	return "Concurrent context use detected; either a Context method was used while a Run() is in progress, or Context methods are being called from multiple goroutines. Failing invocation."
}

func (core *Core) NewStateMachine(ctx context.Context, headers []*pbinternal.Header) (*StateMachine, error) {
	if !core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer core.coreMutex.Unlock()

	params := pbinternal.VmNewParameters{}
	params.SetHeaders(headers)
	inputPtr, inputLen := core.transferInputStructToWasmMemory(ctx, &params)

	core.callStack[0] = inputPtr
	core.callStack[1] = inputLen
	err := core.vmNew.CallWithStack(ctx, core.callStack)
	out := core.callStack[0]
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_new: %e", err)
	}

	output := pbinternal.VmNewReturn{}
	core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return nil, wasmFailureToGoError(output.GetFailure())
	}
	return &StateMachine{
		core:      core,
		vmPointer: uint64(output.GetPointer())}, nil
}

type StateMachine struct {
	core      *Core
	vmPointer uint64
}

func (sm *StateMachine) GetResponseHead(ctx context.Context) (*pbinternal.VmGetResponseHeadReturn, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmGetResponseHead.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_get_response_head: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmGetResponseHeadReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	return &output, nil
}

func (sm *StateMachine) NotifyInputClosed(ctx context.Context) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmNotifyInputClosed.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_notify_input_closed: %e", err)
	}
	return nil
}

// NotifyInput feeds input bytes to the core. It returns true when the input made
// progress, that is when the caller should run DoProgress (or IsReadyToExecute)
// again. It returns false when the bytes were buffered without completing anything
// (e.g. a partial message, or an entry nobody awaits yet), in which case the caller
// can simply wait for more input.
func (sm *StateMachine) NotifyInput(ctx context.Context, bytes []byte) (bool, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferBytesToWasmMemory(ctx, bytes)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmNotifyInput.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return false, fmt.Errorf("error when calling vm_notify_input: %e", err)
	}

	return sm.core.callStack[0] != 0, nil
}

func (sm *StateMachine) NotifyError(ctx context.Context, message string, stacktrace string) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmNotifyError{}
	params.SetMessage(message)
	params.SetStacktrace(stacktrace)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmNotifyError.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_notify_error: %e", err)
	}

	return nil
}

func (sm *StateMachine) IsReadyToExecute(ctx context.Context) (bool, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmIsReadyToExecute.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return false, fmt.Errorf("error when calling vm_is_ready_to_execute: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmIsReadyToExecuteReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return false, wasmFailureToGoError(output.GetFailure())
	}

	return output.GetReady(), nil
}

func (sm *StateMachine) IsCompleted(ctx context.Context, handle uint32) (bool, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = uint64(handle)
	err := sm.core.vmIsCompleted.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return false, fmt.Errorf("error when calling vm_is_completed: %e", err)
	}

	if sm.core.callStack[0] == 0 {
		return false, nil
	}
	return true, nil
}

func (sm *StateMachine) IsProcessing(ctx context.Context) (bool, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmIsProcessing.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return false, fmt.Errorf("error when calling vm_is_processing: %e", err)
	}

	if sm.core.callStack[0] == 0 {
		return false, nil
	}
	return true, nil
}

type SuspensionError struct{}

func (s SuspensionError) Error() string {
	return "Suspended"
}

type DoProgressResult interface {
	isDoProgressResult()
}

type DoProgressAnyCompleted struct{}

func (DoProgressAnyCompleted) isDoProgressResult() {}

type DoProgressCancelSignalReceived struct{}

func (DoProgressCancelSignalReceived) isDoProgressResult() {}

type DoProgressWaitingExternalProgress struct{}

func (DoProgressWaitingExternalProgress) isDoProgressResult() {}

type DoProgressExecuteRun struct {
	Handle uint32
}

func (DoProgressExecuteRun) isDoProgressResult() {}

func (sm *StateMachine) DoProgress(ctx context.Context, handles []uint32) (DoProgressResult, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmDoProgressParameters{}
	params.SetHandles(handles)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmDoProgress.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_do_progress: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmDoProgressReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return nil, wasmFailureToGoError(output.GetFailure())
	}
	if output.HasSuspended() {
		return nil, SuspensionError{}
	}
	if output.HasAnyCompleted() {
		return DoProgressAnyCompleted{}, nil
	}
	if output.HasWaitingExternalProgress() {
		return DoProgressWaitingExternalProgress{}, nil
	}
	if output.HasCancelSignalReceived() {
		return DoProgressCancelSignalReceived{}, nil
	}
	if output.HasExecuteRun() {
		return DoProgressExecuteRun{
			Handle: output.GetExecuteRun(),
		}, nil
	}
	panic("Missing result")
}

type Value interface {
	isValue()
}

type ValueVoid struct{}

func (ValueVoid) isValue() {}

type ValueSuccess struct {
	Success []byte
}

func (ValueSuccess) isValue() {}

type ValueFailure struct {
	Failure *pbinternal.TerminalFailure
}

func (ValueFailure) isValue() {}

type ValueStateKeys struct {
	Keys []string
}

func (ValueStateKeys) isValue() {}

type ValueInvocationId struct {
	InvocationId string
}

func (ValueInvocationId) isValue() {}

type ValueExecuteRun struct {
	Handle uint32
}

func (ValueExecuteRun) isValue() {}

func (sm *StateMachine) TakeNotification(ctx context.Context, handle uint32) (Value, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = uint64(handle)
	err := sm.core.vmTakeNotification.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_take_notification: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmTakeNotificationReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return nil, wasmFailureToGoError(output.GetFailure())
	}
	if output.HasSuspended() {
		return nil, SuspensionError{}
	}
	if output.HasNotReady() {
		return nil, nil
	}

	value := output.GetValue()
	if value.HasVoid() {
		return ValueVoid{}, nil
	}
	if value.HasSuccess() {
		return ValueSuccess{Success: value.GetSuccess()}, nil
	}
	if value.HasFailure() {
		return ValueFailure{
			Failure: value.GetFailure(),
		}, nil
	}
	if value.HasStateKeys() {
		return ValueStateKeys{
			Keys: value.GetStateKeys().GetKeys(),
		}, nil
	}
	if value.HasInvocationId() {
		return ValueInvocationId{
			InvocationId: value.GetInvocationId(),
		}, nil
	}
	panic("Missing result")
}

// TakeOutput returns an error only in case of a state machine error. Never returns EOF.
func (sm *StateMachine) TakeOutput(ctx context.Context) ([]byte, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmTakeOutput.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_take_output: %e", err)
	}
	out := sm.core.callStack[0]

	return sm.core.transferBytesFromWasmMemory(ctx, out), nil
}

func (sm *StateMachine) SysInput(ctx context.Context) (*pbinternal.VmSysInputReturn_Input, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmSysInput.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return nil, fmt.Errorf("error when calling vm_sys_input: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmSysInputReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return nil, wasmFailureToGoError(output.GetFailure())
	}

	return output.GetOk(), nil
}

func (sm *StateMachine) SysStateGet(ctx context.Context, input *pbinternal.VmSysStateGetParameters) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysStateGet.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_state_get: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysStateGetKeys(ctx context.Context) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmSysStateGetKeys.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_state_get_keys: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysStateSet(ctx context.Context, input *pbinternal.VmSysStateSetParameters) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysStateSet.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_state_set: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysStateClear(ctx context.Context, key string) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysStateClearParameters{}
	params.SetKey(key)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysStateClear.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_state_clear: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysStateClearAll(ctx context.Context) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmSysStateClearAll.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_state_clear_all: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmSysInputReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}

	return nil
}

func (sm *StateMachine) SysSleep(ctx context.Context, name string, duration time.Duration) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	now := time.Now()
	params := pbinternal.VmSysSleepParameters{}
	params.SetWakeUpTimeSinceUnixEpochMillis(uint64(now.Add(duration).UnixMilli()))
	params.SetNowSinceUnixEpochMillis(uint64(now.UnixMilli()))
	params.SetName(name)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysSleep.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_sleep: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysAwakeable(ctx context.Context) (string, uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmSysAwakeable.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return "", 0, fmt.Errorf("error when calling vm_sys_awakable: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmSysAwakeableReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return "", 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetOk().GetId(), output.GetOk().GetHandle(), nil
}

func (sm *StateMachine) SysSignal(ctx context.Context, name string) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysSignalParameters{}
	params.SetName(name)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysSignal.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_signal: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysCompleteSignal(ctx context.Context, input *pbinternal.VmSysCompleteSignalParameters) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysCompleteSignal.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_complete_signal: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysCall(ctx context.Context, input *pbinternal.VmSysCallParameters) (uint32, uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysCall.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, 0, fmt.Errorf("error when calling vm_sys_call: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmSysCallReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetOk().GetInvocationIdHandle(), output.GetOk().GetResultHandle(), nil
}

func (sm *StateMachine) SysSend(ctx context.Context, input *pbinternal.VmSysSendParameters) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysSend.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_send: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysCancelInvocation(ctx context.Context, invocationId string) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysCancelInvocation{}
	params.SetInvocationId(invocationId)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysCancelInvocation.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_cancel_invocation: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysAttachInvocation(ctx context.Context, invocationId string) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysAttachInvocation{}
	params.SetInvocationId(invocationId)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysAttachInvocation.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_attach_invocation: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysCompleteAwakeable(ctx context.Context, input *pbinternal.VmSysCompleteAwakeableParameters) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysCompleteAwakeable.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_complete_awakeable: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysPromiseGet(ctx context.Context, key string) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysPromiseGetParameters{}
	params.SetKey(key)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysPromiseGet.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_promise_get: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysPromisePeek(ctx context.Context, key string) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysPromisePeekParameters{}
	params.SetKey(key)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysPromisePeek.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_promise_peek: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysPromiseComplete(ctx context.Context, input *pbinternal.VmSysPromiseCompleteParameters) (uint32, error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysPromiseComplete.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, fmt.Errorf("error when calling vm_sys_promise_complete: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.SimpleSysAsyncResultReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, wasmFailureToGoError(output.GetFailure())
	}
	return output.GetHandle(), nil
}

func (sm *StateMachine) SysRun(ctx context.Context, name string) (handle uint32, replayed bool, err error) {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	params := pbinternal.VmSysRunParameters{}
	params.SetName(name)
	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, &params)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err = sm.core.vmSysRun.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return 0, false, fmt.Errorf("error when calling vm_sys_run: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.VmSysRunReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return 0, false, wasmFailureToGoError(output.GetFailure())
	}
	run := output.GetOk()
	return run.GetHandle(), run.GetReplayed(), nil
}

func (sm *StateMachine) ProposeRunCompletion(ctx context.Context, input *pbinternal.VmProposeRunCompletionParameters) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmProposeRunCompletion.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_propose_run_completion: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysWriteOutput(ctx context.Context, input *pbinternal.VmSysWriteOutputParameters) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	inputPtr, inputLen := sm.core.transferInputStructToWasmMemory(ctx, input)

	sm.core.callStack[0] = sm.vmPointer
	sm.core.callStack[1] = inputPtr
	sm.core.callStack[2] = inputLen
	err := sm.core.vmSysWriteOutput.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_write_output: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) SysEnd(ctx context.Context) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmSysEnd.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_sys_end: %e", err)
	}
	out := sm.core.callStack[0]

	output := pbinternal.GenericEmptyReturn{}
	sm.core.transferOutputStructFromWasmMemory(ctx, out, &output)

	if output.HasFailure() {
		return wasmFailureToGoError(output.GetFailure())
	}
	return nil
}

func (sm *StateMachine) Free(ctx context.Context) error {
	if !sm.core.coreMutex.TryLock() {
		panic(concurrentContextUseError{})
	}
	defer sm.core.coreMutex.Unlock()

	sm.core.callStack[0] = sm.vmPointer
	err := sm.core.vmFree.CallWithStack(ctx, sm.core.callStack)
	if err != nil {
		return fmt.Errorf("error when calling vm_free: %e", err)
	}
	return nil
}

// -- Memory tingling

func wasmFailureToGoError(failure *pbinternal.RetryableFailure) error {
	return errors.NewRetryableError(
		fmt.Errorf("%s", failure.GetMessage()),
		errors.WithCode(errors.Code(failure.GetCode())),
	)
}

func (core *Core) transferInputStructToWasmMemory(ctx context.Context, t proto.Message) (uint64, uint64) {
	buffer, err := proto.Marshal(t)
	if err != nil {
		log.Panicln(err)
	}
	return core.transferBytesToWasmMemory(ctx, buffer)
}

func (core *Core) transferBytesToWasmMemory(ctx context.Context, b []byte) (uint64, uint64) {
	bufferLen := uint64(len(b))

	// Allocate the memory we need. The de-allocation happens in the shared core.
	core.callStack[0] = bufferLen
	err := core.allocate.CallWithStack(ctx, core.callStack)
	if err != nil {
		log.Panicln(err)
	}
	namePtr := core.callStack[0]

	// The pointer is a linear memory offset, which is where we write the name.
	if !core.mod.Memory().Write(uint32(namePtr), b) {
		log.Panicf("Memory.Write(%d, %d) out of range of memory size %d", namePtr, bufferLen, core.mod.Memory().Size())
	}

	return namePtr, bufferLen
}

func (core *Core) transferOutputStructFromWasmMemory(ctx context.Context, packedPtr uint64, v proto.Message) {
	buffer := core.transferBytesFromWasmMemory(ctx, packedPtr)
	err := proto.Unmarshal(buffer, v)
	if err != nil {
		log.Panicln(fmt.Errorf("WTF buf: %s err: %e", string(buffer), err))
	}
}

func (core *Core) transferBytesFromWasmMemory(ctx context.Context, packedPtr uint64) []byte {
	resPtr := uint32(packedPtr >> 32)
	resSize := uint32(packedPtr)

	bytes, ok := core.mod.Memory().Read(resPtr, resSize)
	if !ok {
		log.Panicf("Memory.Read(%d, %d) out of range of memory size %d",
			resPtr, resSize, core.mod.Memory().Size())
	}
	tmp := make([]byte, len(bytes))
	copy(tmp, bytes)

	core.callStack[0] = uint64(resPtr)
	core.callStack[1] = uint64(resSize)
	err := core.deallocate.CallWithStack(ctx, core.callStack)
	if err != nil {
		log.Panicln(err)
	}

	return tmp
}
