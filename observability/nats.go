package observability

import (
	"context"
	"strings"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	HeaderRequestID = "x-request-id"
	HeaderEnduserID = "x-enduser-id"
	HeaderTenantID  = "x-tenant-id"
)

// NATSHeaderCarrier adapts nats.Header as an OpenTelemetry TextMapCarrier
// without HTTP MIME key canonicalization. Keys such as "traceparent" remain
// strictly case-preserving.
type NATSHeaderCarrier nats.Header

var _ propagation.TextMapCarrier = (NATSHeaderCarrier)(nil)

// Get retrieves the first value for key, checking exact case first and falling
// back to case-insensitive lookup if a producer sent mixed-case headers.
func (c NATSHeaderCarrier) Get(key string) string {
	if c == nil {
		return ""
	}
	if vals := c[key]; len(vals) > 0 {
		return vals[0]
	}
	for k, vals := range c {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

// Set stores value under key using exact key casing (never canonicalized).
func (c NATSHeaderCarrier) Set(key, value string) {
	if c == nil {
		return
	}
	c[key] = []string{value}
}

// Keys returns the exact header keys stored in the carrier.
func (c NATSHeaderCarrier) Keys() []string {
	if len(c) == 0 {
		return nil
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// NATSContext holds correlation metadata extracted from NATS message headers
// and the active OpenTelemetry span context.
type NATSContext struct {
	RequestID string
	UserID    string
	TenantID  string
	TraceID   string
	SpanID    string
}

// Correlation holds standard structured logging correlation fields propagated
// through context.Context.
type Correlation struct {
	TenantID  string
	DBName    string
	BranchID  int64
	BillID    int64
	EventID   string
	RequestID string
	UserID    string
	TraceID   string
	SpanID    string
}

type correlationKey struct{}

// WithCorrelation merges non-empty fields of corr into the existing
// Correlation stored on ctx.
func WithCorrelation(ctx context.Context, corr Correlation) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	merged := CorrelationFromContext(ctx)
	if corr.TenantID != "" {
		merged.TenantID = corr.TenantID
	}
	if corr.DBName != "" {
		merged.DBName = corr.DBName
	}
	if corr.BranchID > 0 {
		merged.BranchID = corr.BranchID
	}
	if corr.BillID > 0 {
		merged.BillID = corr.BillID
	}
	if corr.EventID != "" {
		merged.EventID = corr.EventID
	}
	if corr.RequestID != "" {
		merged.RequestID = corr.RequestID
	}
	if corr.UserID != "" {
		merged.UserID = corr.UserID
	}
	if corr.TraceID != "" {
		merged.TraceID = corr.TraceID
	}
	if corr.SpanID != "" {
		merged.SpanID = corr.SpanID
	}
	return context.WithValue(ctx, correlationKey{}, merged)
}

// CorrelationFromContext returns the Correlation stored on ctx, if any.
func CorrelationFromContext(ctx context.Context) Correlation {
	if ctx == nil {
		return Correlation{}
	}
	if v, ok := ctx.Value(correlationKey{}).(Correlation); ok {
		return v
	}
	return Correlation{}
}

// ExtractNATSContext extracts W3C traceparent/tracestate/baggage and
// x-request-id / x-enduser-id / x-tenant-id from incoming NATS headers using
// the case-preserving NATSHeaderCarrier.
func ExtractNATSContext(ctx context.Context, hdr nats.Header) (context.Context, NATSContext) {
	if ctx == nil {
		ctx = context.Background()
	}
	carrier := NATSHeaderCarrier(hdr)
	ctx = otel.GetTextMapPropagator().Extract(ctx, carrier)

	meta := NATSContext{
		RequestID: strings.TrimSpace(carrier.Get(HeaderRequestID)),
		UserID:    strings.TrimSpace(carrier.Get(HeaderEnduserID)),
		TenantID:  strings.TrimSpace(carrier.Get(HeaderTenantID)),
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		meta.TraceID = sc.TraceID().String()
		meta.SpanID = sc.SpanID().String()
	}

	ctx = WithCorrelation(ctx, Correlation{
		RequestID: meta.RequestID,
		UserID:    meta.UserID,
		TenantID:  meta.TenantID,
		TraceID:   meta.TraceID,
		SpanID:    meta.SpanID,
	})
	return ctx, meta
}

// InjectNATSContext injects the active OpenTelemetry span context, baggage,
// and correlation headers into hdr using exact lowercase header keys.
func InjectNATSContext(ctx context.Context, hdr nats.Header) nats.Header {
	if hdr == nil {
		hdr = nats.Header{}
	}
	carrier := NATSHeaderCarrier(hdr)
	if ctx != nil {
		otel.GetTextMapPropagator().Inject(ctx, carrier)
		corr := CorrelationFromContext(ctx)
		if corr.RequestID != "" {
			carrier.Set(HeaderRequestID, corr.RequestID)
		}
		if corr.UserID != "" {
			carrier.Set(HeaderEnduserID, corr.UserID)
		}
		if corr.TenantID != "" {
			carrier.Set(HeaderTenantID, corr.TenantID)
		}
	}
	return hdr
}
