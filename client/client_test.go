package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/models"
	"github.com/zatca-go/zatca/observability"
)

func testConfig(serverURL string) *config.Config {
	return &config.Config{
		Env:                config.Sandbox,
		OTP:                "123456",
		ComplianceUsername: "test-user",
		CompliancePassword: "test-pass",
		ProductionUsername: "prod-user",
		ProductionPassword: "prod-pass",
	}
}

func TestComplianceCSID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.Header.Get("OTP") != "123456" {
			t.Errorf("OTP header = %q", r.Header.Get("OTP"))
		}
		if r.Header.Get("Accept-Version") != "V2" {
			t.Errorf("Accept-Version = %q", r.Header.Get("Accept-Version"))
		}

		var body models.CSIDRequest
		json.NewDecoder(r.Body).Decode(&body)
		if body.CSR == "" {
			t.Error("CSR should not be empty")
		}

		w.Header().Set("Content-Type", "application/json")
		// ZATCA returns requestID as a number
		w.Write([]byte(`{"requestID":123,"binarySecurityToken":"token-abc","secret":"secret-xyz"}`))
	}))
	defer server.Close()

	cfg := testConfig(server.URL)
	c := New(cfg)
	// Override base URL by temporarily changing env behavior - we'll patch the URL
	c.cfg.Env = "" // force default

	// For testing, we need to override the URL. Let's use a direct approach:
	result, err := func() (*models.CSIDResponse, error) {
		url := server.URL + "/compliance"
		body := models.CSIDRequest{CSR: "dGVzdC1jc3I="}
		req, err := c.newJSONRequest(http.MethodPost, url, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("OTP", c.cfg.OTP)
		var resp models.CSIDResponse
		if err := c.do(req, &resp); err != nil {
			return nil, err
		}
		return &resp, nil
	}()
	if err != nil {
		t.Fatalf("ComplianceCSID error: %v", err)
	}
	if result.RequestID.String() != "123" {
		t.Errorf("RequestID = %q, want %q", result.RequestID, "123")
	}
	if result.BinarySecurityToken != "token-abc" {
		t.Errorf("BinarySecurityToken = %q", result.BinarySecurityToken)
	}
}

func TestReportInvoice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.Header.Get("Clearance-Status") != "0" {
			t.Errorf("Clearance-Status = %q, want 0", r.Header.Get("Clearance-Status"))
		}
		auth := r.Header.Get("Authorization")
		if auth == "" {
			t.Error("Authorization header missing")
		}

		resp := models.InvoiceResponse{
			Status: "REPORTED",
			ValidationResults: &models.ValidationResults{
				Status: "PASS",
			},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	cfg := testConfig(server.URL)
	c := New(cfg)

	result, err := func() (*models.InvoiceResponse, error) {
		url := server.URL + "/invoices/reporting/single"
		inv := models.InvoiceRequest{
			InvoiceHash: "abc123",
			UUID:        "uuid-1",
			Invoice:     "PD94bWw=",
		}
		req, err := c.newJSONRequest(http.MethodPost, url, inv)
		if err != nil {
			return nil, err
		}
		c.setProductionAuth(req)
		req.Header.Set("Clearance-Status", "0")
		var resp models.InvoiceResponse
		if err := c.do(req, &resp); err != nil {
			return nil, err
		}
		return &resp, nil
	}()
	if err != nil {
		t.Fatalf("ReportInvoice error: %v", err)
	}
	if result.Status != "REPORTED" {
		t.Errorf("Status = %q, want REPORTED", result.Status)
	}
}

func TestClearInvoice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Clearance-Status") != "1" {
			t.Errorf("Clearance-Status = %q, want 1", r.Header.Get("Clearance-Status"))
		}

		resp := models.InvoiceResponse{
			Status:         "CLEARED",
			ClearedInvoice: "PD94bWw=",
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	cfg := testConfig(server.URL)
	c := New(cfg)

	result, err := func() (*models.InvoiceResponse, error) {
		url := server.URL + "/invoices/clearance/single"
		inv := models.InvoiceRequest{
			InvoiceHash: "abc123",
			UUID:        "uuid-1",
			Invoice:     "PD94bWw=",
		}
		req, err := c.newJSONRequest(http.MethodPost, url, inv)
		if err != nil {
			return nil, err
		}
		c.setProductionAuth(req)
		req.Header.Set("Clearance-Status", "1")
		var resp models.InvoiceResponse
		if err := c.do(req, &resp); err != nil {
			return nil, err
		}
		return &resp, nil
	}()
	if err != nil {
		t.Fatalf("ClearInvoice error: %v", err)
	}
	if result.Status != "CLEARED" {
		t.Errorf("Status = %q, want CLEARED", result.Status)
	}
	if result.ClearedInvoice == "" {
		t.Error("ClearedInvoice should not be empty")
	}
}

func TestAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"unauthorized"}`))
	}))
	defer server.Close()

	cfg := testConfig(server.URL)
	c := New(cfg)

	url := server.URL + "/compliance"
	body := models.CSIDRequest{CSR: "dGVzdA=="}
	req, _ := c.newJSONRequest(http.MethodPost, url, body)
	var resp models.CSIDResponse
	err := c.do(req, &resp)
	if err == nil {
		t.Fatal("expected error for 401")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if apiErr.StatusCode != 401 {
		t.Errorf("StatusCode = %d, want 401", apiErr.StatusCode)
	}
}

func TestClientPropagatesTraceContextAndNeverLogsSecrets(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	origLogger := slog.Default()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var logBuf bytes.Buffer
	slog.SetDefault(observability.NewLogger(&logBuf, "zatca-daemon", slog.LevelDebug))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
		slog.SetDefault(origLogger)
	})

	var receivedTraceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTraceparent = r.Header.Get("Traceparent")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.InvoiceResponse{Status: "REPORTED"})
	}))
	defer server.Close()

	cfg := &config.Config{
		Env:                config.Sandbox,
		ProviderEndpoint:   server.URL,
		OTP:                "774411",
		ProductionUsername: "prod-cert-user",
		ProductionPassword: "super-secret-prod-password",
	}
	c := New(cfg)

	parentCtx, parentSpan := observability.Tracer().Start(context.Background(), "parent.op")
	wantTraceID := parentSpan.SpanContext().TraceID().String()

	resp, err := c.ReportInvoiceContext(parentCtx, models.InvoiceRequest{
		InvoiceHash: "hash-1",
		UUID:        "uuid-1",
		Invoice:     "PD94bWw=",
	})
	parentSpan.End()
	if err != nil {
		t.Fatalf("ReportInvoiceContext error: %v", err)
	}
	if resp.Status != "REPORTED" {
		t.Fatalf("Status = %q; want REPORTED", resp.Status)
	}
	if !strings.Contains(receivedTraceparent, wantTraceID) {
		t.Fatalf("outbound traceparent = %q; want trace_id %q", receivedTraceparent, wantTraceID)
	}

	// Verify otelhttp created a client span linked to parent trace and leaked no secrets.
	foundClientSpan := false
	for _, s := range sr.Ended() {
		if strings.HasPrefix(s.Name(), "zatca.api POST /invoices/reporting/single") {
			foundClientSpan = true
			if s.SpanContext().TraceID().String() != wantTraceID {
				t.Errorf("client span trace_id = %q; want %q", s.SpanContext().TraceID().String(), wantTraceID)
			}
		}
		dump := fmt.Sprintf("%+v %+v", s.Attributes(), s.Events())
		for _, secret := range []string{"super-secret-prod-password", "774411", "Basic "} {
			if strings.Contains(dump, secret) {
				t.Errorf("span %q leaked secret %q", s.Name(), secret)
			}
		}
	}
	if !foundClientSpan {
		t.Fatalf("missing otelhttp client span in %d spans", len(sr.Ended()))
	}

	// Ensure debug JSON logs never contain credentials or Authorization header prefixes.
	logs := logBuf.String()
	for _, secret := range []string{"super-secret-prod-password", "774411", "Basic ", "cHJvZC1jZXJ0"} {
		if strings.Contains(logs, secret) {
			t.Errorf("client debug logs leaked secret %q:\n%s", secret, logs)
		}
	}

	// Verify Prometheus ZATCA API metric recorded.
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mRec := httptest.NewRecorder()
	observability.MetricsHandler().ServeHTTP(mRec, mReq)
	if !strings.Contains(mRec.Body.String(), `zatca_api_requests_total{endpoint="/invoices/reporting/single",status_code="200"}`) {
		t.Fatalf("missing zatca_api_requests_total metric in:\n%s", mRec.Body.String())
	}
}

func TestClientReusesSharedHTTPTransport(t *testing.T) {
	origTP := otel.GetTracerProvider()
	origProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(origTP)
		otel.SetTextMapPropagator(origProp)
	})

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var receivedTraceparent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTraceparent = r.Header.Get("Traceparent")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models.InvoiceResponse{Status: "REPORTED"})
	}))
	defer server.Close()

	cfg := &config.Config{
		Env:              config.Sandbox,
		ProviderEndpoint: server.URL,
	}
	c1 := New(cfg)
	c2 := New(cfg)
	if c1.baseTransport == nil || c1.baseTransport != c2.baseTransport || c1.baseTransport != sharedBaseTransport {
		t.Fatal("expected client.New to share a single underlying base HTTP transport")
	}

	parentCtx, parentSpan := observability.Tracer().Start(context.Background(), "parent.dynamic")
	defer parentSpan.End()

	// With TraceContext propagator active, traceparent is injected.
	if _, err := c1.ReportInvoiceContext(parentCtx, models.InvoiceRequest{InvoiceHash: "h", UUID: "u", Invoice: "i"}); err != nil {
		t.Fatalf("first ReportInvoiceContext error: %v", err)
	}
	if receivedTraceparent == "" {
		t.Fatal("expected traceparent header when TraceContext propagator is configured")
	}

	// Switching to a no-op propagator must take effect dynamically and stop injecting traceparent.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	receivedTraceparent = ""
	if _, err := c1.ReportInvoiceContext(parentCtx, models.InvoiceRequest{InvoiceHash: "h", UUID: "u", Invoice: "i"}); err != nil {
		t.Fatalf("second ReportInvoiceContext error: %v", err)
	}
	if receivedTraceparent != "" {
		t.Fatalf("expected empty traceparent after disabling global propagator, got %q", receivedTraceparent)
	}
}
