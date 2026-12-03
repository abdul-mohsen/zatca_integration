package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/models"
	"github.com/zatca-go/zatca/observability"
)

var sharedBaseTransport = newSharedBaseTransport()

func newSharedBaseTransport() http.RoundTripper {
	if t, ok := http.DefaultTransport.(*http.Transport); ok && t != nil {
		return t.Clone()
	}
	return http.DefaultTransport
}

// dynamicPropagator delegates every Inject/Extract/Fields call to the current
// global OpenTelemetry TextMapPropagator rather than freezing it at construction.
type dynamicPropagator struct{}

func (dynamicPropagator) Inject(ctx context.Context, carrier propagation.TextMapCarrier) {
	otel.GetTextMapPropagator().Inject(ctx, carrier)
}

func (dynamicPropagator) Extract(ctx context.Context, carrier propagation.TextMapCarrier) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, carrier)
}

func (dynamicPropagator) Fields() []string {
	return otel.GetTextMapPropagator().Fields()
}

// Client is the ZATCA API client.
type Client struct {
	cfg           *config.Config
	baseTransport http.RoundTripper
	httpClient    *http.Client
}

// New creates a new ZATCA API client from config.
func New(cfg *config.Config) *Client {
	return &Client{
		cfg:           cfg,
		baseTransport: sharedBaseTransport,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
			Transport: otelhttp.NewTransport(
				sharedBaseTransport,
				otelhttp.WithPropagators(dynamicPropagator{}),
				otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
					return fmt.Sprintf("zatca.api %s %s", r.Method, observability.NormalizeZATCAEndpoint(r.URL.Path))
				}),
			),
		},
	}
}

// --- Compliance CSID (Onboarding) ---

// ComplianceCSID requests a compliance CSID from ZATCA.
// The csr should be the base64-encoded PEM content (entire PEM including headers).
func (c *Client) ComplianceCSID(csr string) (*models.CSIDResponse, error) {
	return c.ComplianceCSIDContext(context.Background(), csr)
}

// ComplianceCSIDContext requests a compliance CSID from ZATCA using ctx for
// tracing and cancellation.
func (c *Client) ComplianceCSIDContext(ctx context.Context, csr string) (*models.CSIDResponse, error) {
	url := c.cfg.BaseURL() + "/compliance"
	body := models.CSIDRequest{CSR: csr}

	req, err := c.newJSONRequestContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, err
	}
	req.Header["OTP"] = []string{c.cfg.OTP}
	// No basic auth for compliance CSID — only OTP

	var resp models.CSIDResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("ComplianceCSID: %w", err)
	}
	return &resp, nil
}

// --- Compliance Invoice Check ---

// ComplianceCheck submits an invoice for compliance validation.
func (c *Client) ComplianceCheck(invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	return c.ComplianceCheckContext(context.Background(), invoice)
}

// ComplianceCheckContext submits an invoice for compliance validation using ctx.
func (c *Client) ComplianceCheckContext(ctx context.Context, invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	url := c.cfg.BaseURL() + "/compliance/invoices"

	req, err := c.newJSONRequestContext(ctx, http.MethodPost, url, invoice)
	if err != nil {
		return nil, err
	}
	c.setComplianceAuth(req)

	var resp models.InvoiceResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("ComplianceCheck: %w", err)
	}
	return &resp, nil
}

// --- Production CSID (Onboarding) ---

// ProductionCSID requests a production CSID after passing compliance.
func (c *Client) ProductionCSID(complianceRequestID string) (*models.CSIDResponse, error) {
	return c.ProductionCSIDContext(context.Background(), complianceRequestID)
}

// ProductionCSIDContext requests a production CSID using ctx.
func (c *Client) ProductionCSIDContext(ctx context.Context, complianceRequestID string) (*models.CSIDResponse, error) {
	url := c.cfg.BaseURL() + "/production/csids"
	body := models.ProductionCSIDRequest{ComplianceRequestID: complianceRequestID}

	req, err := c.newJSONRequestContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, err
	}
	c.setComplianceAuth(req)

	var resp models.CSIDResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("ProductionCSID: %w", err)
	}
	return &resp, nil
}

// --- Production CSID (Renewal) ---

// RenewProductionCSID renews a production CSID.
// The csr should be the base64-encoded PEM content (entire PEM including headers).
func (c *Client) RenewProductionCSID(csr string) (*models.CSIDResponse, error) {
	return c.RenewProductionCSIDContext(context.Background(), csr)
}

// RenewProductionCSIDContext renews a production CSID using ctx.
func (c *Client) RenewProductionCSIDContext(ctx context.Context, csr string) (*models.CSIDResponse, error) {
	url := c.cfg.BaseURL() + "/production/csids"
	body := models.RenewalRequest{CSR: csr}

	req, err := c.newJSONRequestContext(ctx, http.MethodPatch, url, body)
	if err != nil {
		return nil, err
	}
	c.setProductionAuth(req)
	req.Header["OTP"] = []string{c.cfg.OTP}

	var resp models.CSIDResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("RenewProductionCSID: %w", err)
	}
	return &resp, nil
}

// --- Reporting API ---

// ReportInvoice reports a simplified invoice (B2C).
func (c *Client) ReportInvoice(invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	return c.ReportInvoiceContext(context.Background(), invoice)
}

// ReportInvoiceContext reports a simplified invoice (B2C) using ctx.
func (c *Client) ReportInvoiceContext(ctx context.Context, invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	url := c.cfg.BaseURL() + "/invoices/reporting/single"

	req, err := c.newJSONRequestContext(ctx, http.MethodPost, url, invoice)
	if err != nil {
		return nil, err
	}
	c.setProductionAuth(req)
	req.Header.Set("Clearance-Status", "0")

	var resp models.InvoiceResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("ReportInvoice: %w", err)
	}
	return &resp, nil
}

// --- Clearance API ---

// ClearInvoice clears a standard invoice (B2B).
func (c *Client) ClearInvoice(invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	return c.ClearInvoiceContext(context.Background(), invoice)
}

// ClearInvoiceContext clears a standard invoice (B2B) using ctx.
func (c *Client) ClearInvoiceContext(ctx context.Context, invoice models.InvoiceRequest) (*models.InvoiceResponse, error) {
	url := c.cfg.BaseURL() + "/invoices/clearance/single"

	req, err := c.newJSONRequestContext(ctx, http.MethodPost, url, invoice)
	if err != nil {
		return nil, err
	}
	c.setProductionAuth(req)
	req.Header.Set("Clearance-Status", "1")

	var resp models.InvoiceResponse
	if err := c.do(req, &resp); err != nil {
		return nil, fmt.Errorf("ClearInvoice: %w", err)
	}
	return &resp, nil
}

// --- Helpers ---

func (c *Client) newJSONRequest(method, url string, body any) (*http.Request, error) {
	return c.newJSONRequestContext(context.Background(), method, url, body)
}

func (c *Client) newJSONRequestContext(ctx context.Context, method, url string, body any) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, fmt.Errorf("encoding request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Version", "V2")
	req.Header.Set("Accept-Language", "en")

	env := ""
	if c != nil && c.cfg != nil {
		env = string(c.cfg.Env)
	}
	slog.DebugContext(ctx, "prepared ZATCA API request",
		"step", "zatca_api",
		"method", method,
		"endpoint", observability.NormalizeZATCAEndpoint(req.URL.Path),
		"env", env,
	)
	return req, nil
}

func (c *Client) setComplianceAuth(req *http.Request) {
	userPresent := c.cfg.ComplianceUsername != ""
	passPresent := c.cfg.CompliancePassword != ""
	if userPresent && passPresent {
		token := base64.StdEncoding.EncodeToString(
			[]byte(c.cfg.ComplianceUsername + ":" + c.cfg.CompliancePassword),
		)
		req.Header.Set("Authorization", "Basic "+token)
		slog.DebugContext(req.Context(), "configured ZATCA compliance auth",
			"step", "zatca_api",
			"auth_configured", true,
		)
	} else {
		slog.DebugContext(req.Context(), "ZATCA compliance credentials missing",
			"step", "zatca_api",
			"auth_configured", false,
			"auth_user_configured", userPresent,
			"auth_cred_configured", passPresent,
		)
	}
}

func (c *Client) setProductionAuth(req *http.Request) {
	userPresent := c.cfg.ProductionUsername != ""
	passPresent := c.cfg.ProductionPassword != ""
	if userPresent && passPresent {
		token := base64.StdEncoding.EncodeToString(
			[]byte(c.cfg.ProductionUsername + ":" + c.cfg.ProductionPassword),
		)
		req.Header.Set("Authorization", "Basic "+token)
		slog.DebugContext(req.Context(), "configured ZATCA production auth",
			"step", "zatca_api",
			"auth_configured", true,
		)
	} else {
		slog.DebugContext(req.Context(), "ZATCA production credentials missing",
			"step", "zatca_api",
			"auth_configured", false,
			"auth_user_configured", userPresent,
			"auth_cred_configured", passPresent,
		)
	}
}

// APIError is returned when the API responds with a non-2xx status.
type APIError struct {
	StatusCode int
	Body       string
	Response   *models.InvoiceResponse
}

func (e *APIError) Error() string {
	return fmt.Sprintf("ZATCA API error (HTTP %d): %s", e.StatusCode, e.Body)
}

func (c *Client) do(req *http.Request, result any) error {
	ctx := req.Context()
	endpoint := observability.NormalizeZATCAEndpoint(req.URL.Path)
	start := time.Now()

	slog.DebugContext(ctx, "sending ZATCA API request",
		"step", "zatca_api",
		"method", req.Method,
		"endpoint", endpoint,
		"auth_configured", req.Header.Get("Authorization") != "",
	)

	resp, err := c.httpClient.Do(req)
	dur := time.Since(start)
	if err != nil {
		observability.RecordZATCAAPIRequest(endpoint, 0, true, dur)
		slog.DebugContext(ctx, "ZATCA API transport error",
			"step", "zatca_api",
			"endpoint", endpoint,
			"duration_ms", dur.Milliseconds(),
			"status", "error",
			"error", observability.ScrubErrorString(err),
		)
		return fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	observability.RecordZATCAAPIRequest(endpoint, resp.StatusCode, false, dur)

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.DebugContext(ctx, "ZATCA API returned non-2xx status",
			"step", "zatca_api",
			"endpoint", endpoint,
			"status_code", resp.StatusCode,
			"duration_ms", dur.Milliseconds(),
			"status", "error",
		)
		apiErr := &APIError{StatusCode: resp.StatusCode, Body: string(bodyBytes)}
		var providerResponse models.InvoiceResponse
		if len(bodyBytes) > 0 && json.Unmarshal(bodyBytes, &providerResponse) == nil {
			apiErr.Response = &providerResponse
		}
		return apiErr
	}

	slog.DebugContext(ctx, "ZATCA API request completed",
		"step", "zatca_api",
		"endpoint", endpoint,
		"status_code", resp.StatusCode,
		"duration_ms", dur.Milliseconds(),
		"status", "ok",
	)

	if result != nil && len(bodyBytes) > 0 {
		if err := json.Unmarshal(bodyBytes, result); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}
