package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/stretchr/testify/require"
)

func TestSelectServiceDiscoveryProtocolVersion(t *testing.T) {
	require.Equal(t, ServiceDiscoveryProtocolVersion_V6, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v4+json, application/vnd.restate.endpointmanifest.v5+json, application/vnd.restate.endpointmanifest.v6+json"))
	require.Equal(t, ServiceDiscoveryProtocolVersion_V5, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v4+json, application/vnd.restate.endpointmanifest.v5+json"))
	require.Equal(t, ServiceDiscoveryProtocolVersion_UNKNOWN, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v7+json"))
}

func noop(restate.Context, restate.Void) (restate.Void, error) { return restate.Void{}, nil }

func TestDiscoveryPreemptable(t *testing.T) {
	var logs bytes.Buffer
	r := NewRestate().
		WithLogger(slog.NewTextHandler(&logs, nil), true).
		Bind(restate.NewService("NonPreemptable", restate.WithPreemptable(false)).
			Handler("overridden", restate.NewServiceHandler(noop, restate.WithPreemptable(true))).
			Handler("inherited", restate.NewServiceHandler(noop))).
		Bind(restate.NewService("Default").
			Handler("greet", restate.NewServiceHandler(noop)))

	discover := func(version ServiceDiscoveryProtocolVersion) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/discover", nil)
		req.Header.Set("accept", serviceDiscoveryProtocolVersionToHeaderValue(version))
		rec := httptest.NewRecorder()
		r.handleDiscoveryRequest(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, serviceDiscoveryProtocolVersionToHeaderValue(version), rec.Header().Get("Content-Type"))
		var manifest map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &manifest))
		return manifest
	}
	byName := func(arr any, name string) map[string]any {
		for _, e := range arr.([]any) {
			if m := e.(map[string]any); m["name"] == name {
				return m
			}
		}
		t.Fatalf("%s not found", name)
		return nil
	}

	// V6: emitted only where explicitly set
	v6 := discover(ServiceDiscoveryProtocolVersion_V6)
	nonPreemptable := byName(v6["services"], "NonPreemptable")
	require.Equal(t, false, nonPreemptable["preemptable"])
	require.Equal(t, true, byName(nonPreemptable["handlers"], "overridden")["preemptable"])
	require.NotContains(t, byName(nonPreemptable["handlers"], "inherited"), "preemptable")
	defaultService := byName(v6["services"], "Default")
	require.NotContains(t, defaultService, "preemptable")
	require.NotContains(t, byName(defaultService["handlers"], "greet"), "preemptable")
	require.NotContains(t, logs.String(), "preemptable")

	// Below V6: dropped with a warning, discovery doesn't fail
	for _, version := range []ServiceDiscoveryProtocolVersion{ServiceDiscoveryProtocolVersion_V4, ServiceDiscoveryProtocolVersion_V5} {
		logs.Reset()
		manifest := discover(version)
		svc := byName(manifest["services"], "NonPreemptable")
		require.NotContains(t, svc, "preemptable")
		require.Len(t, svc["handlers"], 2)
		for _, h := range svc["handlers"].([]any) {
			require.NotContains(t, h, "preemptable")
		}
		require.Contains(t, logs.String(), "The 'preemptable' option is set")
		require.Contains(t, logs.String(), "NonPreemptable/overridden")
	}
}
