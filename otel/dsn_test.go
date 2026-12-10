package otel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
)

func TestDSNPath(t *testing.T) {
	dsn, err := ParseDSN("https://token@collector.example.org/project%20one/")
	require.NoError(t, err)
	require.Equal(t, "/project one/", dsn.Path)
	require.Equal(t, "https://collector.example.org:443/project%20one/", dsn.SiteURL())
	require.Equal(t, "collector.example.org:443", dsn.OTLPHttpEndpoint())
}

func TestOTLPExportersUseDSNPath(t *testing.T) {
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	dsn, err := ParseDSN(server.URL + "/project%20one/")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conf := &config{}

	traces := otlpTraceClient(conf, dsn)
	require.NoError(t, traces.Start(ctx))
	defer traces.Stop(ctx)
	require.NoError(t, traces.UploadTraces(ctx, nil))

	metrics, err := otlpmetricClient(ctx, conf, dsn)
	require.NoError(t, err)
	defer metrics.Shutdown(ctx)
	require.NoError(t, metrics.Export(ctx, &metricdata.ResourceMetrics{Resource: resource.Empty()}))

	logs, err := newOtlpLogExporter(ctx, conf, dsn)
	require.NoError(t, err)
	defer logs.Shutdown(ctx)
	require.NoError(t, logs.Export(ctx, []sdklog.Record{{}}))

	close(requests)
	var paths []string
	for request := range requests {
		paths = append(paths, request)
	}
	require.Equal(t, []string{
		"/project%20one/v1/traces",
		"/project%20one/v1/metrics",
		"/project%20one/v1/logs",
	}, paths)
}
