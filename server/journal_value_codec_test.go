package server

import (
	"context"
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/encoding"
	"github.com/stretchr/testify/require"
)

type noopCodec struct{}

func (noopCodec) Encode(_ context.Context, data []byte) ([]byte, error) { return data, nil }
func (noopCodec) Decode(_ context.Context, data []byte) ([]byte, error) { return data, nil }

func TestJournalValueCodecDiscovery(t *testing.T) {
	newServer := func() *Restate {
		return NewRestate().Bind(restate.NewService("Svc").
			Handler("json", restate.NewServiceHandler(func(ctx restate.Context, in string) (string, error) { return in, nil })).
			Handler("void", restate.NewServiceHandler(func(ctx restate.Context, in restate.Void) (restate.Void, error) { return in, nil })))
	}
	inputs := func(r *Restate) (json, void *encoding.InputPayload) {
		endpoint, err := r.discover(maxServiceDiscoveryProtocolVersion)
		require.NoError(t, err)
		// Handlers are sorted by name
		return endpoint.Services[0].Handlers[0].Input, endpoint.Services[0].Handlers[1].Input
	}

	json, void := inputs(newServer())
	require.Equal(t, "application/json", *json.ContentType)
	require.Nil(t, void.ContentType)

	json, void = inputs(newServer().WithJournalValueCodec(noopCodec{}))
	require.Equal(t, "application/json", *json.ContentType)
	require.Equal(t, "*/*", *void.ContentType)
	require.False(t, void.Required)
}
