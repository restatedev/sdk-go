package ingress_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
)

// prefixCodec marks encoded values with a prefix, making them easy to assert on.
type prefixCodec struct{}

func (prefixCodec) Encode(_ context.Context, data []byte) ([]byte, error) {
	return append([]byte("enc:"), data...), nil
}

func (prefixCodec) Decode(_ context.Context, data []byte) ([]byte, error) {
	decoded, ok := bytes.CutPrefix(data, []byte("enc:"))
	if !ok {
		return nil, errors.New("missing prefix")
	}
	return decoded, nil
}

// funcCodec encodes with the given function, and doesn't decode.
type funcCodec func(data []byte) ([]byte, error)

func (f funcCodec) Encode(_ context.Context, data []byte) ([]byte, error) { return f(data) }
func (funcCodec) Decode(_ context.Context, data []byte) ([]byte, error)   { return data, nil }

func TestJournalValueCodec(t *testing.T) {
	var requests int
	var method, contentType, body, response string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		b, _ := io.ReadAll(r.Body)
		method, contentType, body = r.Method, r.Header.Get("Content-Type"), string(b)
		_, _ = w.Write([]byte(response))
	}))
	defer srv.Close()
	client := ingress.NewClient(srv.URL, ingress.WithJournalValueCodec(prefixCodec{}))

	t.Run("request", func(t *testing.T) {
		response = `enc:"out"`
		out, err := ingress.Service[string, string](client, "Svc", "handler").Request(t.Context(), "in")
		require.NoError(t, err)
		require.Equal(t, "out", out)
		require.Equal(t, `enc:"in"`, body)
		require.Equal(t, "application/json", contentType)
	})

	t.Run("void request gets a content type", func(t *testing.T) {
		response = "enc:"
		_, err := ingress.Service[restate.Void, restate.Void](client, "Svc", "handler").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		require.Equal(t, "enc:", body)
		require.Equal(t, "application/json", contentType)
	})

	t.Run("void request encoded as empty gets no content type", func(t *testing.T) {
		response = ""
		identity := funcCodec(func(data []byte) ([]byte, error) { return data, nil })
		client := ingress.NewClient(srv.URL, ingress.WithJournalValueCodec(identity))
		_, err := ingress.Service[restate.Void, restate.Void](client, "Svc", "handler").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		require.Empty(t, body)
		require.Empty(t, contentType)
	})

	t.Run("encode failure", func(t *testing.T) {
		requests = 0
		failing := funcCodec(func(data []byte) ([]byte, error) { return data, errors.New("encode failure") })
		client := ingress.NewClient(srv.URL, ingress.WithJournalValueCodec(failing))
		_, err := ingress.Service[string, string](client, "Svc", "handler").Request(t.Context(), "in")
		require.ErrorContains(t, err, "encode failure")
		require.Zero(t, requests, "the value must not be sent")
	})

	t.Run("send response is not decoded, attach is", func(t *testing.T) {
		response = `{"invocationId":"inv_1","status":"Accepted"}`
		inv, err := ingress.Service[string, string](client, "Svc", "handler").Send(t.Context(), "in")
		require.NoError(t, err)
		require.Equal(t, "inv_1", inv.Id())
		require.Equal(t, `enc:"in"`, body)

		response = `enc:"out"`
		for _, get := range []func(context.Context) (string, error){inv.Attach, inv.Output} {
			out, err := get(t.Context())
			require.NoError(t, err)
			require.Equal(t, "out", out)
			require.Equal(t, http.MethodGet, method)
			require.Empty(t, body)
			require.Empty(t, contentType)
		}
	})

	t.Run("decode failure", func(t *testing.T) {
		response = `"plaintext"`
		_, err := ingress.Service[string, string](client, "Svc", "handler").Request(t.Context(), "in")
		require.ErrorContains(t, err, "missing prefix")
	})
}
