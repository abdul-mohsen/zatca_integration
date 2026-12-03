package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestNATSHeaderCarrierPreservesCase(t *testing.T) {
	hdr := nats.Header{}
	carrier := NATSHeaderCarrier(hdr)

	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	carrier.Set("traceparent", tp)
	carrier.Set("tracestate", "vendor=value")
	carrier.Set("baggage", "k=v")
	carrier.Set("x-request-id", "req-123")
	carrier.Set("x-enduser-id", "user-456")
	carrier.Set("x-tenant-id", "tenant-acme")

	// Exact lowercase key must be stored; canonical HTTP key must NOT exist.
	if _, ok := hdr["traceparent"]; !ok {
		t.Fatalf("expected exact lowercase key 'traceparent' in nats.Header, got keys %v", carrier.Keys())
	}
	if _, ok := hdr["Traceparent"]; ok {
		t.Fatalf("nats.Header must never canonicalize 'traceparent' to 'Traceparent'")
	}
	if got := http.Header(hdr).Get("traceparent"); got != "" {
		t.Fatalf("expected http.Header cast to miss lowercase key, got %q", got)
	}
	if got := carrier.Get("traceparent"); got != tp {
		t.Fatalf("carrier.Get(traceparent) = %q; want %q", got, tp)
	}
	if got := carrier.Get("x-request-id"); got != "req-123" {
		t.Fatalf("carrier.Get(x-request-id) = %q; want req-123", got)
	}
	if got := carrier.Get("x-enduser-id"); got != "user-456" {
		t.Fatalf("carrier.Get(x-enduser-id) = %q; want user-456", got)
	}
	if got := carrier.Get("x-tenant-id"); got != "tenant-acme" {
		t.Fatalf("carrier.Get(x-tenant-id) = %q; want tenant-acme", got)
	}
}

func TestExtractNATSContextPropagatesIntoChildSpansAndJSONLogs(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	origLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
		slog.SetDefault(origLogger)
	})

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(defaultPropagator())

	var logBuf bytes.Buffer
	slog.SetDefault(NewLogger(&logBuf, "zatca-daemon", slog.LevelDebug))

	const (
		wantTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		wantParent  = "00f067aa0ba902b7"
	)
	hdr := nats.Header{
		"traceparent":  []string{"00-" + wantTraceID + "-" + wantParent + "-01"},
		"tracestate":   []string{"rojo=00f067aa0ba902b7"},
		"baggage":      []string{"env=prod"},
		"x-request-id": []string{"req-abc-123"},
		"x-enduser-id": []string{"usr-789"},
		"x-tenant-id":  []string{"acme-0001"},
	}

	ctx, meta := ExtractNATSContext(context.Background(), hdr)
	if meta.TraceID != wantTraceID {
		t.Fatalf("meta.TraceID = %q; want %q", meta.TraceID, wantTraceID)
	}
	if meta.SpanID != wantParent {
		t.Fatalf("meta.SpanID = %q; want %q", meta.SpanID, wantParent)
	}
	if meta.RequestID != "req-abc-123" || meta.UserID != "usr-789" || meta.TenantID != "acme-0001" {
		t.Fatalf("meta = %+v; want request/user/tenant extracted", meta)
	}
	if got := baggage.FromContext(ctx).Member("env").Value(); got != "prod" {
		t.Fatalf("baggage env = %q; want prod", got)
	}

	ctx = WithCorrelation(ctx, Correlation{
		DBName:   "tenant_acme",
		BranchID: 7,
		BillID:   42,
		EventID:  "evt-1",
	})
	childCtx, span := Tracer().Start(ctx, "zatca.test.child")
	childSpanID := span.SpanContext().SpanID().String()
	slog.InfoContext(childCtx, "processing item",
		"step", "test_step",
		"status", "ok",
		"duration_ms", int64(15),
	)
	span.End()

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("recorded spans = %d; want 1", len(ended))
	}
	if got := ended[0].SpanContext().TraceID().String(); got != wantTraceID {
		t.Fatalf("child span trace_id = %q; want %q", got, wantTraceID)
	}
	if got := ended[0].Parent().SpanID().String(); got != wantParent {
		t.Fatalf("child span parent_span_id = %q; want %q", got, wantParent)
	}

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("log output is not valid JSON: %v\nraw: %s", err, logBuf.String())
	}
	checks := map[string]any{
		"service":     "zatca-daemon",
		"tenant_id":   "acme-0001",
		"db_name":     "tenant_acme",
		"branch_id":   float64(7),
		"bill_id":     float64(42),
		"event_id":    "evt-1",
		"request_id":  "req-abc-123",
		"trace_id":    wantTraceID,
		"span_id":     childSpanID,
		"user_id":     "usr-789",
		"duration_ms": float64(15),
		"step":        "test_step",
		"status":      "ok",
	}
	for k, want := range checks {
		if got := entry[k]; got != want {
			t.Errorf("log[%q] = %#v; want %#v (full log: %s)", k, got, want, logBuf.String())
		}
	}
}

func TestInitNoOpWhenOTELEnvUnsetStillPropagatesTraceID(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	origLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
		slog.SetDefault(origLogger)
	})

	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_SERVICE_NAME",
		"OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_PROPAGATORS",
		"OTEL_TRACES_SAMPLER",
		"OTEL_TRACES_SAMPLER_ARG",
		"OTEL_SDK_DISABLED",
	} {
		t.Setenv(k, "")
	}

	var logBuf bytes.Buffer
	shutdown, err := InitWithOptions(context.Background(), Options{LogWriter: &logBuf})
	if err != nil {
		t.Fatalf("InitWithOptions() error = %v", err)
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown() error = %v", err)
		}
	}()

	if _, isNoop := otel.GetTracerProvider().(noop.TracerProvider); !isNoop {
		t.Fatalf("TracerProvider = %T; want noop.TracerProvider when OTLP endpoint is unset", otel.GetTracerProvider())
	}

	// Incoming traceparent must still produce real trace_id in logs and child contexts.
	const wantTraceID = "0af7651916cd43dd8448eb211c80319c"
	const wantSpanID = "b7ad6b7169203331"
	hdr := nats.Header{
		"traceparent":  []string{"00-" + wantTraceID + "-" + wantSpanID + "-01"},
		"x-request-id": []string{"req-noop-1"},
		"x-enduser-id": []string{"usr-noop-1"},
	}

	ctx, meta := ExtractNATSContext(context.Background(), hdr)
	if meta.TraceID != wantTraceID {
		t.Fatalf("meta.TraceID = %q; want %q", meta.TraceID, wantTraceID)
	}

	childCtx, span := Tracer().Start(ctx, "zatca.noop.child")
	defer span.End()

	if got := trace.SpanContextFromContext(childCtx).TraceID().String(); got != wantTraceID {
		t.Fatalf("childCtx trace_id = %q; want %q under no-op TracerProvider", got, wantTraceID)
	}

	slog.InfoContext(childCtx, "noop trace check", "step", "check", "status", "ok")

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("invalid JSON log: %v\nraw: %s", err, logBuf.String())
	}
	if entry["service"] != "zatca-daemon" {
		t.Errorf("service = %v; want zatca-daemon", entry["service"])
	}
	if entry["trace_id"] != wantTraceID {
		t.Errorf("trace_id = %v; want %q", entry["trace_id"], wantTraceID)
	}
	if entry["request_id"] != "req-noop-1" || entry["user_id"] != "usr-noop-1" {
		t.Errorf("missing correlation fields in log: %v", entry)
	}

	// Outbound injection must also preserve lowercase traceparent.
	out := InjectNATSContext(childCtx, nil)
	if !strings.Contains(out.Get("traceparent"), wantTraceID) {
		t.Fatalf("InjectNATSContext traceparent = %q; want trace_id %q", out.Get("traceparent"), wantTraceID)
	}
}

func TestServiceNameResolution(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	if got := ServiceName(); got != "zatca-daemon" {
		t.Fatalf("default ServiceName() = %q; want zatca-daemon", got)
	}

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=prod,service.name=zatca-custom-attr")
	if got := ServiceName(); got != "zatca-custom-attr" {
		t.Fatalf("attr ServiceName() = %q; want zatca-custom-attr", got)
	}

	t.Setenv("OTEL_SERVICE_NAME", "zatca-explicit")
	if got := ServiceName(); got != "zatca-explicit" {
		t.Fatalf("env ServiceName() = %q; want zatca-explicit", got)
	}
}

func TestInitGracefulWithUnreachableCollector(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	origLogger := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
		slog.SetDefault(origLogger)
	})

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_traceidratio")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "1.0")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "200")

	var logBuf bytes.Buffer
	shutdown, err := InitWithOptions(context.Background(), Options{LogWriter: &logBuf})
	if err != nil {
		t.Fatalf("InitWithOptions() with unreachable collector must not error, got %v", err)
	}

	// Emit a span and shut down with a short timeout — must not block or panic.
	_, span := Tracer().Start(context.Background(), "zatca.test.unreachable")
	span.End()

	shutCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = shutdown(shutCtx)
}

func TestMetricsExpositionContainsZATCAMetrics(t *testing.T) {
	RecordBillSubmission("success", 120*time.Millisecond)
	RecordOnboardingAttempt("success", 2*time.Second)
	RecordZATCAAPIRequest("/e-invoicing/core/invoices/reporting/single", 200, false, 50*time.Millisecond)
	SetActiveTenantWorkers(2)
	SetActiveBranchWorkers(3)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	MetricsHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, metricName := range []string{
		`zatca_bill_submissions_total{outcome="success"}`,
		"zatca_bill_submission_duration_seconds_count",
		`zatca_onboarding_attempts_total{outcome="success"}`,
		"zatca_onboarding_duration_seconds_count",
		"zatca_api_requests_total",
		"zatca_api_request_duration_seconds",
		"zatca_active_tenant_workers",
		"zatca_active_branch_workers",
	} {
		if !strings.Contains(body, metricName) {
			t.Errorf("/metrics output missing %q", metricName)
		}
	}
	if strings.Contains(body, `tenant="`) {
		t.Errorf("/metrics output must not emit tenant labels (stripped downstream by Alloy):\n%s", body)
	}
}
