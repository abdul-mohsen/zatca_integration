package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/provider"
	"github.com/zatca-go/zatca/queue"
	"github.com/zatca-go/zatca/secutil"
	"github.com/zatca-go/zatca/tenant"
)

func installTestTelemetry(t *testing.T) (*tracetest.SpanRecorder, *bytes.Buffer) {
	t.Helper()
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	origLogger := slog.Default()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "zatca-daemon", slog.LevelDebug))

	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
		slog.SetDefault(origLogger)
	})
	return sr, &logBuf
}

func spanAttrMap(s sdktrace.ReadOnlySpan) map[string]any {
	out := make(map[string]any, len(s.Attributes()))
	for _, kv := range s.Attributes() {
		out[string(kv.Key)] = kv.Value.AsInterface()
	}
	return out
}

func TestHandleDeliveryPropagatesNATSHeadersIntoSpansAndJSONLogs(t *testing.T) {
	sr, logBuf := installTestTelemetry(t)

	msg := daemonProviderMessage()
	invoice := daemonProviderInvoice(msg)
	stream, _, _, _, tc := newDaemonProviderPipeline(t, provider.ScenarioAccepted, msg, invoice)

	nc := startNATS(t)
	subject := fmt.Sprintf("zatca.bill.%s.%d", msg.DBName, msg.BranchID)
	deliveries, err := nc.SubscribeSync(subject)
	if err != nil {
		t.Fatal(err)
	}
	reply := nats.NewInbox()
	acks, err := nc.SubscribeSync(reply)
	if err != nil {
		t.Fatal(err)
	}

	const (
		wantTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		wantParent  = "00f067aa0ba902b7"
	)
	natsMsg := &nats.Msg{
		Subject: subject,
		Reply:   reply,
		Data:    mustJSON(t, msg),
		Header: nats.Header{
			"traceparent":  []string{"00-" + wantTraceID + "-" + wantParent + "-01"},
			"tracestate":   []string{"app=erp"},
			"x-request-id": []string{"req-bill-99"},
			"x-enduser-id": []string{"cashier-17"},
			"x-tenant-id":  []string{msg.TenantKey},
		},
	}
	if err := nc.PublishMsg(natsMsg); err != nil {
		t.Fatal(err)
	}
	raw, err := deliveries.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatalf("delivery did not arrive: %v", err)
	}

	handleDelivery(stream, tc, msg.DBName, msg.BranchID, raw)
	if _, err := acks.NextMsg(time.Second); err != nil {
		t.Fatalf("expected ACK: %v", err)
	}

	var consumerSpan, submitSpan sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		switch s.Name() {
		case "zatca.bill.process":
			consumerSpan = s
		case "zatca.bill.submit":
			submitSpan = s
		}
	}
	if consumerSpan == nil {
		t.Fatalf("missing zatca.bill.process span; recorded spans: %d", len(sr.Ended()))
	}
	if consumerSpan.SpanKind() != trace.SpanKindConsumer {
		t.Errorf("span kind = %v; want Consumer", consumerSpan.SpanKind())
	}
	if got := consumerSpan.SpanContext().TraceID().String(); got != wantTraceID {
		t.Errorf("trace_id = %q; want %q", got, wantTraceID)
	}
	if got := consumerSpan.Parent().SpanID().String(); got != wantParent {
		t.Errorf("parent span_id = %q; want %q", got, wantParent)
	}
	attrs := spanAttrMap(consumerSpan)
	if attrs["tenant.id"] != msg.TenantKey ||
		attrs["db.name"] != msg.DBName ||
		attrs["branch.id"] != msg.BranchID ||
		attrs["erp.bill_id"] != msg.ID ||
		attrs["erp.event_id"] != msg.EventID ||
		attrs["request.id"] != "req-bill-99" ||
		attrs["enduser.id"] != "cashier-17" {
		t.Errorf("unexpected span attributes: %#v", attrs)
	}

	if submitSpan == nil {
		t.Fatalf("missing child zatca.bill.submit span")
	}
	if submitSpan.SpanContext().TraceID().String() != wantTraceID {
		t.Errorf("child submit span trace_id = %q; want %q", submitSpan.SpanContext().TraceID().String(), wantTraceID)
	}
	if submitSpan.Parent().SpanID() != consumerSpan.SpanContext().SpanID() {
		t.Errorf("child submit span parent = %s; want %s", submitSpan.Parent().SpanID(), consumerSpan.SpanContext().SpanID())
	}

	// Verify structured JSON log contains all standard correlation fields.
	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	foundProcessed := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("non-JSON log line: %v (%s)", err, line)
		}
		if entry["msg"] == "bill processed" {
			foundProcessed = true
			if entry["service"] != "zatca-daemon" ||
				entry["tenant_id"] != msg.TenantKey ||
				entry["db_name"] != msg.DBName ||
				entry["branch_id"] != float64(msg.BranchID) ||
				entry["bill_id"] != float64(msg.ID) ||
				entry["event_id"] != msg.EventID ||
				entry["request_id"] != "req-bill-99" ||
				entry["user_id"] != "cashier-17" ||
				entry["trace_id"] != wantTraceID ||
				entry["span_id"] != consumerSpan.SpanContext().SpanID().String() ||
				entry["step"] != "bill_process" ||
				entry["status"] != "ok" {
				t.Errorf("bill processed log missing expected fields: %#v", entry)
			}
			durVal, hasDur := entry["duration_ms"]
			if !hasDur {
				t.Errorf("bill processed log missing duration_ms: %#v", entry)
			} else if f, ok := durVal.(float64); !ok || f != float64(int64(f)) {
				t.Errorf("bill processed duration_ms = %#v; want integer milliseconds", durVal)
			}
		}
	}
	if !foundProcessed {
		t.Fatalf("expected 'bill processed' JSON log line; got:\n%s", logBuf.String())
	}
}

func TestOnboardResponderPreservesTraceAcrossAsyncHandoffAndRedactsSecrets(t *testing.T) {
	sr, logBuf := installTestTelemetry(t)
	t.Setenv("ZATCA_ENC_KEY", "enc-key-secret-value-xyz")

	const (
		secretOTP     = "849201"
		secretPrivKey = "-----BEGIN EC PRIVATE KEY-----\nMHQCAQEEISuperPrivateKeySecretBody\n-----END EC PRIVATE KEY-----"
		secretCSID    = "csid-prod-secret-998877"
		wantTraceID   = "5cf92f3577b34da6a3ce929d0e0e9999"
		wantParent    = "11f067aa0ba902b7"
	)

	origOnboard := runOnboardBranch
	origAlert := sendAlertEmail
	t.Cleanup(func() {
		runOnboardBranch = origOnboard
		sendAlertEmail = origAlert
	})
	sendAlertEmail = func(string, string, string, error) {}

	var gotChildTraceID string
	runOnboardBranch = func(ctx context.Context, _ *sql.DB, _ *config.Config, branchID int64, otp string, _ *secutil.Key) error {
		_, child := observability.Tracer().Start(ctx, "zatca.onboard.test_child")
		gotChildTraceID = child.SpanContext().TraceID().String()
		child.End()
		// Simulate a worst-case failure error echoing OTP, private key, and CSID secret.
		return fmt.Errorf("onboard failed for branch %d otp=%s key=%s production_secret=%s enc=enc-key-secret-value-xyz",
			branchID, otp, secretPrivKey, secretCSID)
	}

	nc := startNATS(t)
	tc := &tenantCtx{
		tenant: tenant.Tenant{
			Name:       "Acme",
			TenantKey:  "acme-0001",
			DBName:     "tenant_acme",
			AlertEmail: "ops@example.com",
		},
		cfg: &config.Config{Env: config.Sandbox},
	}

	var wg sync.WaitGroup
	sub, err := subscribeOnboardResponder(nc, nil, tc, nil, &wg)
	if err != nil {
		t.Fatalf("subscribeOnboardResponder: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}

	reqPayload := queue.OnboardRequest{
		DBName:    "tenant_acme",
		TenantKey: "acme-0001",
		BranchID:  9,
		OTP:       secretOTP,
	}
	reqMsg := &nats.Msg{
		Subject: queue.OnboardSubject(reqPayload.DBName, reqPayload.BranchID),
		Data:    mustJSON(t, reqPayload),
		Header: nats.Header{
			"traceparent":  []string{"00-" + wantTraceID + "-" + wantParent + "-01"},
			"x-request-id": []string{"req-onboard-77"},
			"x-enduser-id": []string{"admin-42"},
			"x-tenant-id":  []string{"acme-0001"},
		},
	}
	replyMsg, err := nc.RequestMsg(reqMsg, 5*time.Second)
	if err != nil {
		t.Fatalf("NATS onboard request failed: %v", err)
	}
	var reply queue.OnboardReply
	if err := json.Unmarshal(replyMsg.Data, &reply); err != nil || !reply.Accepted {
		t.Fatalf("unexpected onboard reply: %s (err=%v)", replyMsg.Data, err)
	}

	// Wait for the detached async onboarding goroutine to finish.
	wg.Wait()

	if gotChildTraceID != wantTraceID {
		t.Fatalf("async onboard goroutine trace_id = %q; want %q", gotChildTraceID, wantTraceID)
	}

	var onboardSpan sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == "zatca.branch.onboard" {
			onboardSpan = s
		}
		// Ensure NO span anywhere leaks OTP, private key, CSID secret, or enc key.
		serialized := fmt.Sprintf("%+v %+v %+v", s.Attributes(), s.Events(), s.Status())
		for _, forbidden := range []string{secretOTP, "ISuperPrivateKeySecretBody", secretCSID, "enc-key-secret-value-xyz"} {
			if strings.Contains(serialized, forbidden) {
				t.Errorf("span %q leaked secret %q: %s", s.Name(), forbidden, serialized)
			}
		}
	}
	if onboardSpan == nil {
		t.Fatalf("missing zatca.branch.onboard span")
	}
	if onboardSpan.SpanKind() != trace.SpanKindConsumer {
		t.Errorf("onboard span kind = %v; want Consumer", onboardSpan.SpanKind())
	}
	if onboardSpan.SpanContext().TraceID().String() != wantTraceID {
		t.Errorf("onboard span trace_id = %q; want %q", onboardSpan.SpanContext().TraceID().String(), wantTraceID)
	}
	if onboardSpan.Parent().SpanID().String() != wantParent {
		t.Errorf("onboard span parent = %q; want %q", onboardSpan.Parent().SpanID().String(), wantParent)
	}
	attrs := spanAttrMap(onboardSpan)
	if attrs["tenant.id"] != "acme-0001" ||
		attrs["db.name"] != "tenant_acme" ||
		attrs["branch.id"] != int64(9) ||
		attrs["request.id"] != "req-onboard-77" ||
		attrs["enduser.id"] != "admin-42" {
		t.Errorf("unexpected onboard span attrs: %#v", attrs)
	}

	// Ensure NO JSON log line leaks any secret.
	rawLogs := logBuf.String()
	for _, forbidden := range []string{secretOTP, "ISuperPrivateKeySecretBody", secretCSID, "enc-key-secret-value-xyz"} {
		if strings.Contains(rawLogs, forbidden) {
			t.Errorf("JSON logs leaked secret %q:\n%s", forbidden, rawLogs)
		}
	}
	if !strings.Contains(rawLogs, wantTraceID) {
		t.Errorf("JSON logs missing propagated trace_id %q:\n%s", wantTraceID, rawLogs)
	}
}

func TestMonitorMuxMetricsAuthAndHealthzPreserved(t *testing.T) {
	readiness := func(context.Context) daemonReadinessReport {
		return daemonReadinessReport{
			Status:        "healthy",
			Ready:         true,
			ActiveWorkers: 1,
		}
	}
	natsProxy := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("nats-varz"))
	})

	t.Run("Bearer METRICS_TOKEN protects /metrics and preserves Basic Auth /healthz", func(t *testing.T) {
		mux := newMonitorMux(readiness, natsProxy, "monitor-pass", "metrics-secret-token", observability.MetricsHandler())

		// Valid Bearer token -> 200 Prometheus text.
		req := httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		req.Header.Set("Authorization", "Bearer metrics-secret-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics with valid Bearer = %d; want 200", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "zatca_active_branch_workers") {
			t.Fatalf("GET /metrics missing Prometheus metric output: %s", rec.Body.String())
		}

		// Invalid Bearer -> 401.
		req = httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		req.Header.Set("Authorization", "Bearer wrong-token")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET /metrics with wrong Bearer = %d; want 401", rec.Code)
		}

		// Missing Authorization -> 401.
		req = httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET /metrics without auth = %d; want 401", rec.Code)
		}

		// Basic auth alone is rejected on /metrics when METRICS_TOKEN is explicitly configured.
		req = httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		req.SetBasicAuth("monitor", "monitor-pass")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET /metrics with Basic auth when METRICS_TOKEN set = %d; want 401", rec.Code)
		}

		// /healthz continues to require Basic auth with MONITOR_PASS and returns readiness JSON.
		req = httptest.NewRequest(http.MethodGet, "http://localhost/healthz", nil)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET /healthz without auth = %d; want 401", rec.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "http://localhost/healthz", nil)
		req.SetBasicAuth("monitor", "monitor-pass")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"healthy"`) {
			t.Fatalf("GET /healthz with Basic auth = %d %q; want 200 healthy", rec.Code, rec.Body.String())
		}
	})

	t.Run("Falls back to Basic Auth MONITOR_PASS on /metrics when METRICS_TOKEN is unset", func(t *testing.T) {
		mux := newMonitorMux(readiness, natsProxy, "monitor-pass", "", observability.MetricsHandler())

		req := httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated /metrics = %d; want 401", rec.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		req.SetBasicAuth("monitor", "monitor-pass")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Basic auth /metrics = %d; want 200", rec.Code)
		}
	})

	t.Run("Fails closed when neither METRICS_TOKEN nor MONITOR_PASS is set", func(t *testing.T) {
		mux := newMonitorMux(readiness, natsProxy, "", "", observability.MetricsHandler())

		req := httptest.NewRequest(http.MethodGet, "http://localhost/metrics", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("/metrics without credentials configured = %d; want 401", rec.Code)
		}

		req = httptest.NewRequest(http.MethodGet, "http://localhost/healthz", nil)
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("/healthz without credentials configured = %d; want 401", rec.Code)
		}
	})
}

func TestHandleDeliveryIgnoresNilMessageSafely(t *testing.T) {
	_, logBuf := installTestTelemetry(t)
	handleDelivery(nil, nil, "tenant_acme", 7, nil)
	if !strings.Contains(logBuf.String(), "ignoring nil NATS delivery") {
		t.Fatalf("expected warning log for nil delivery, got %q", logBuf.String())
	}
}
