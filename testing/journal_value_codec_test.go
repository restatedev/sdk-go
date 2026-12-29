package testing

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/restatedev/sdk-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secret = "s3cr3t"

// encryptingCodec uses random nonces, so encoding the same value twice gives different bytes.
type encryptingCodec struct {
	aead cipher.AEAD
	// failEncodeOf makes Encode fail once for a value containing the given string, panicking if panicOnFail is set
	failEncodeOf atomic.Pointer[string]
	panicOnFail  atomic.Bool
	// failDecode makes Decode fail once with the given error
	failDecode atomic.Pointer[error]
}

func newEncryptingCodec(t *testing.T) *encryptingCodec {
	block, err := aes.NewCipher(bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	aead, err := cipher.NewGCMWithRandomNonce(block)
	require.NoError(t, err)
	return &encryptingCodec{aead: aead}
}

func (c *encryptingCodec) Encode(_ context.Context, data []byte) ([]byte, error) {
	if fail := c.failEncodeOf.Load(); fail != nil && bytes.Contains(data, []byte(*fail)) && c.failEncodeOf.CompareAndSwap(fail, nil) {
		if c.panicOnFail.Load() {
			panic("transient encode panic")
		}
		return nil, errors.New("transient encode failure")
	}
	return c.aead.Seal(nil, nil, data, nil), nil
}

func (c *encryptingCodec) Decode(_ context.Context, data []byte) ([]byte, error) {
	if fail := c.failDecode.Swap(nil); fail != nil {
		return nil, *fail
	}
	return c.aead.Open(nil, nil, data, nil)
}

type CodecService struct{}

func (CodecService) Echo(ctx restate.Context, in string) (string, error) { return in, nil }

func (CodecService) Nothing(ctx restate.Context, _ restate.Void) (restate.Void, error) {
	return restate.Void{}, nil
}

func (CodecService) Run(ctx restate.Context, in string) (string, error) {
	return restate.Run(ctx, func(ctx restate.RunContext) (string, error) { return in + "-run", nil })
}

func (CodecService) WaitSignal(ctx restate.Context, _ restate.Void) (string, error) {
	return restate.Signal[string](ctx, "sig").Result()
}

// Calls exercises the operations addressing other invocations. The sleep makes sure that all of them get replayed.
func (CodecService) Calls(ctx restate.Context, in string) (string, error) {
	called, err := restate.Service[string](ctx, "CodecService", "Echo").Request(in + "-call")
	if err != nil {
		return "", err
	}
	if _, err := restate.Service[restate.Void](ctx, "CodecService", "Nothing").Request(restate.Void{}); err != nil {
		return "", err
	}

	id := restate.ServiceSend(ctx, "CodecService", "Echo").Send(in + "-attach").GetInvocationId()
	attached, err := restate.AttachInvocation[string](ctx, id).Response()
	if err != nil {
		return "", err
	}

	awakeable := restate.Awakeable[string](ctx)
	restate.ResolveAwakeable(ctx, awakeable.Id(), in+"-awakeable")
	awakened, err := awakeable.Result()
	if err != nil {
		return "", err
	}

	if err := restate.Sleep(ctx, 10*time.Millisecond); err != nil {
		return "", err
	}
	return strings.Join([]string{called, attached, awakened}, ","), nil
}

// SendSignal returns the id of the invocation it signaled. ResolveSignal is only replayed if replay is set.
func (CodecService) SendSignal(ctx restate.Context, replay bool) (string, error) {
	waiting := restate.ServiceSend(ctx, "CodecService", "WaitSignal").Send(restate.Void{}).GetInvocationId()
	restate.ResolveSignal(ctx, waiting, "sig", secret+"-signal")
	if replay {
		if err := restate.Sleep(ctx, 10*time.Millisecond); err != nil {
			return "", err
		}
	}
	return waiting, nil
}

// Bad fails to serialize its output, and to deserialize inputs that don't fit.
func (CodecService) Bad(ctx restate.Context, in int8) (json.Number, error) { return secret, nil }

type panickingValue struct{}

func (panickingValue) MarshalJSON() ([]byte, error) { panic(secret) }

func (CodecService) Panic(ctx restate.Context) (panickingValue, error) { return panickingValue{}, nil }

// bad is like [CodecService.Bad], for handlers that don't use reflection, as they have their own serialization code.
func bad[C restate.Context](_ C, in int8) (json.Number, error) { return secret, nil }

type CodecObject struct{}

func (CodecObject) State(ctx restate.ObjectContext, in string) (string, error) {
	restate.Set(ctx, "key", in+"-state")
	if err := restate.Sleep(ctx, 10*time.Millisecond); err != nil {
		return "", err
	}
	return restate.Get[string](ctx, "key")
}

func (CodecObject) Read(ctx restate.ObjectSharedContext, _ restate.Void) (string, error) {
	return restate.Get[string](ctx, "key")
}

type CodecWorkflow struct{}

func (CodecWorkflow) Run(ctx restate.WorkflowContext, in string) (string, error) {
	if err := restate.Promise[string](ctx, "promise").Resolve(in + "-promise"); err != nil {
		return "", err
	}
	if err := restate.Sleep(ctx, 10*time.Millisecond); err != nil {
		return "", err
	}
	peeked, err := restate.Promise[string](ctx, "promise").Peek()
	if err != nil {
		return "", err
	}
	result, err := restate.Promise[string](ctx, "promise").Result()
	return peeked + "," + result, err
}

func TestJournalValueCodec(t *testing.T) {
	codec := newEncryptingCodec(t)
	tEnv := StartWithOptions(t,
		server.NewRestate().
			Bind(restate.Reflect(CodecService{}, restate.WithJournalRetention(time.Hour))).
			Bind(restate.Reflect(CodecObject{}, restate.WithJournalRetention(time.Hour))).
			Bind(restate.Reflect(CodecWorkflow{}, restate.WithJournalRetention(time.Hour))).
			Bind(restate.NewService("PlainService").Handler("Bad", restate.NewServiceHandler(bad[restate.Context]))).
			Bind(restate.NewObject("PlainObject").Handler("Bad", restate.NewObjectHandler(bad[restate.ObjectContext]))).
			Bind(restate.NewWorkflow("PlainWorkflow").Handler("Bad", restate.NewWorkflowHandler(bad[restate.WorkflowContext]))).
			WithJournalValueCodec(codec),
		WithRestateImage("ghcr.io/restatedev/restate:latest"),
		// Suspend at every await point, so that all the commands get replayed
		WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0s"}),
		WithIngressClientOptions(ingress.WithJournalValueCodec(codec)),
	)
	client := tEnv.Ingress()
	// Failing attempts are retried, don't wait for them forever
	timeout := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	service := func(t *testing.T, handler string) (string, error) {
		return ingress.Service[string, string](client, "CodecService", handler).Request(timeout(t), secret)
	}

	t.Run("calls and awakeables", func(t *testing.T) {
		out, err := service(t, "Calls")
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-call,s3cr3t-attach,s3cr3t-awakeable", out)
	})

	signal := func(t *testing.T, replay bool) {
		id, err := ingress.Service[bool, string](client, "CodecService", "SendSignal").Request(timeout(t), replay)
		require.NoError(t, err)
		out, err := ingress.InvocationById[string](client, id).Attach(timeout(t))
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-signal", out)
	}
	t.Run("signal", func(t *testing.T) { signal(t, false) })
	t.Run("replayed signal", func(t *testing.T) {
		t.Skip("sdk-shared-core compares the payload of replayed SendSignal commands even when payload checks are disabled")
		signal(t, true)
	})

	t.Run("run", func(t *testing.T) {
		out, err := service(t, "Run")
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-run", out)
	})

	failRunEncode := func(t *testing.T, panics bool) {
		fail := "-run"
		codec.panicOnFail.Store(panics)
		codec.failEncodeOf.Store(&fail)
		out, err := service(t, "Run")
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-run", out)
		require.Nil(t, codec.failEncodeOf.Load(), "the failure was not triggered")
	}
	t.Run("failure to encode a run result is retried", func(t *testing.T) { failRunEncode(t, false) })
	t.Run("panic when encoding a run result is retried", func(t *testing.T) { failRunEncode(t, true) })

	t.Run("state", func(t *testing.T) {
		out, err := ingress.Object[string, string](client, "CodecObject", "k", "State").Request(timeout(t), secret)
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-state", out)
		out, err = ingress.Object[restate.Void, string](client, "CodecObject", "k", "Read").Request(timeout(t), restate.Void{})
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-state", out)
	})

	t.Run("workflow promises", func(t *testing.T) {
		out, err := ingress.Workflow[string, string](client, "CodecWorkflow", "wf", "Run").Request(timeout(t), secret)
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-promise,s3cr3t-promise", out)
		out, err = ingress.WorkflowHandle[string](client, "CodecWorkflow", "wf").Attach(timeout(t))
		require.NoError(t, err)
		require.Equal(t, "s3cr3t-promise,s3cr3t-promise", out)
	})

	t.Run("void", func(t *testing.T) {
		_, err := ingress.Service[restate.Void, restate.Void](client, "CodecService", "Nothing").Request(timeout(t), restate.Void{})
		require.NoError(t, err)
	})

	t.Run("plaintext input is rejected", func(t *testing.T) {
		plain := ingress.NewClient(fmt.Sprintf("http://localhost:%d", tEnv.IngressPort()))
		_, err := ingress.Service[string, string](plain, "CodecService", "Echo").Request(timeout(t), secret)
		terminalErr := restate.AsTerminalError(err)
		require.NotNil(t, terminalErr, "unexpected error %v", err)
		require.EqualValues(t, http.StatusBadRequest, terminalErr.Code())
	})

	t.Run("empty body is accepted by handlers taking no input", func(t *testing.T) {
		status, res := post(t, tEnv, "CodecService/Nothing", nil)
		require.Equal(t, http.StatusOK, status, res)
	})

	t.Run("retryable failure to decode the input is retried", func(t *testing.T) {
		var fail error = restate.RetryableErrorf("transient decode failure")
		codec.failDecode.Store(&fail)
		// Send, as the client uses the codec to decode responses too
		inv, err := ingress.Service[string, string](client, "CodecService", "Echo").Send(timeout(t), secret)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return codec.failDecode.Load() == nil }, 10*time.Second, 10*time.Millisecond)
		out, err := inv.Attach(timeout(t))
		require.NoError(t, err)
		require.Equal(t, secret, out)
	})

	t.Run("restate stores no plaintext", func(t *testing.T) {
		// Exclude the invocation sent in plaintext above
		journal := query(t, tEnv, "SELECT j.* FROM sys_journal j JOIN sys_invocation i ON i.id = j.id WHERE i.completion_result = 'success'")
		require.Contains(t, journal, "CodecService")
		// Payloads are in hex, make sure that they are there. Names are not encrypted.
		require.Contains(t, strings.ToLower(journal), hex.EncodeToString([]byte("CodecService")))
		for _, stored := range []string{journal, query(t, tEnv, "SELECT * FROM state"), query(t, tEnv, "SELECT * FROM sys_promise")} {
			require.Contains(t, stored, "Codec")
			require.NotContains(t, stored, secret)
			require.NotContains(t, strings.ToLower(stored), hex.EncodeToString([]byte(secret)))
		}
	})

	// Last, as the invocations below are retried forever
	t.Run("serialization failures don't quote the value", func(t *testing.T) {
		number := func(n string) []byte {
			encoded, err := codec.Encode(t.Context(), []byte(n))
			require.NoError(t, err)
			return encoded
		}
		for _, service := range []string{"CodecService", "PlainService", "PlainObject/k", "PlainWorkflow/input"} {
			status, res := post(t, tEnv, service+"/Bad", number("987654"))
			require.Equal(t, http.StatusBadRequest, status, res)
			require.NotContains(t, res, "987654")
		}
		for path, body := range map[string][]byte{
			"CodecService/Panic": nil, "CodecService/Bad": number("1"), "PlainService/Bad": number("1"),
			"PlainObject/k/Bad": number("1"), "PlainWorkflow/output/Bad": number("1"),
		} {
			status, res := post(t, tEnv, path+"/send", body)
			require.Equal(t, http.StatusAccepted, status, res)
			var invocation struct{ InvocationId string }
			require.NoError(t, json.Unmarshal([]byte(res), &invocation))
			// The events would include the stack trace
			require.EventuallyWithT(t, func(t *assert.CollectT) {
				events := query(t, tEnv, fmt.Sprintf("SELECT * FROM sys_journal_events WHERE id = '%s'", invocation.InvocationId))
				require.Contains(t, events, "see the service logs", path)
				require.NotContains(t, events, secret, path)
				require.NotContains(t, events, "goroutine", path)
			}, 10*time.Second, 50*time.Millisecond)
		}
	})
}

// post sends an encoded body to the ingress.
func post(t *testing.T, tEnv *TestEnvironment, path string, body []byte) (int, string) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://localhost:%d/%s", tEnv.IngressPort(), path), bytes.NewReader(body))
	require.NoError(t, err)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	resBody, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(resBody)
}

func query(t require.TestingT, tEnv *TestEnvironment, sql string) string {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://localhost:%d/query", tEnv.AdminPort()), strings.NewReader(fmt.Sprintf(`{"query":%q}`, sql)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	return string(body)
}
