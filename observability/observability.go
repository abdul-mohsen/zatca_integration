package observability

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	defaultServiceName = "zatca-daemon"
	tracerName         = "github.com/zatca-go/zatca"
)

func init() {
	// Register W3C TraceContext + Baggage propagator at package load so
	// ExtractNATSContext works even in tests that do not invoke Init.
	otel.SetTextMapPropagator(defaultPropagator())
}

// Options allows tests to customize Init behavior without touching os.Stdout.
type Options struct {
	LogWriter io.Writer
	LogLevel  *slog.Level
}

// Init configures structured JSON logging to os.Stdout, registers the W3C
// propagator, initializes the Prometheus registry, and configures an OTLP HTTP
// protobuf TracerProvider when OTEL_EXPORTER_OTLP_* is set (or a graceful
// no-op TracerProvider otherwise). It never fails fatally when the collector is
// unreachable.
func Init(ctx context.Context) (func(context.Context) error, error) {
	return InitWithOptions(ctx, Options{})
}

// InitWithOptions behaves like Init while letting callers override the log
// output writer and level (primarily for unit tests).
func InitWithOptions(ctx context.Context, opts Options) (func(context.Context) error, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	serviceName := ServiceName()
	writer := opts.LogWriter
	if writer == nil {
		writer = os.Stdout
	}
	level := parseLogLevel(os.Getenv("LOG_LEVEL"))
	if opts.LogLevel != nil {
		level = *opts.LogLevel
	}

	logger := NewLogger(writer, serviceName, level)
	slog.SetDefault(logger)

	// Always initialize the Prometheus metrics registry.
	_ = DefaultMetrics()

	// Always configure the propagator so incoming W3C traceparent yields real
	// trace_id in structured logs even when no OTLP exporter is configured.
	otel.SetTextMapPropagator(buildPropagator(os.Getenv("OTEL_PROPAGATORS")))

	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		slog.Warn("otel internal error", "step", "otel", "status", "error", "error", ScrubErrorString(err))
	}))

	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		otel.SetTracerProvider(noop.NewTracerProvider())
		return noopShutdown, nil
	}

	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	if endpoint == "" {
		otel.SetTracerProvider(noop.NewTracerProvider())
		return noopShutdown, nil
	}

	protocol := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"))
	if protocol == "" {
		protocol = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	}
	if protocol != "" && !strings.EqualFold(protocol, "http/protobuf") {
		slog.Warn("unsupported OTLP traces protocol; falling back to no-op tracer",
			"step", "otel_init",
			"status", "noop",
			"protocol", protocol,
		)
		otel.SetTracerProvider(noop.NewTracerProvider())
		return noopShutdown, nil
	}

	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		slog.Warn("failed to initialize OTLP HTTP trace exporter; falling back to no-op tracer",
			"step", "otel_init",
			"status", "noop",
			"endpoint", ScrubURL(endpoint),
			"error", ScrubErrorString(err),
		)
		otel.SetTracerProvider(noop.NewTracerProvider())
		return noopShutdown, nil
	}

	res := buildResource(ctx, serviceName)
	sampler := parseSampler(os.Getenv("OTEL_TRACES_SAMPLER"), os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
	)
	otel.SetTracerProvider(tp)

	slog.Info("observability initialized with OTLP trace exporter",
		"step", "otel_init",
		"status", "ok",
		"endpoint", ScrubURL(endpoint),
	)

	return func(shutdownCtx context.Context) error {
		if shutdownCtx == nil {
			shutdownCtx = context.Background()
		}
		return tp.Shutdown(shutdownCtx)
	}, nil
}

func noopShutdown(context.Context) error { return nil }

// Tracer returns the package-scoped OpenTelemetry tracer backed by the active
// global TracerProvider.
func Tracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

// ServiceName resolves the configured service name from OTEL_SERVICE_NAME or
// OTEL_RESOURCE_ATTRIBUTES, defaulting to "zatca-daemon".
func ServiceName() string {
	if v := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")); v != "" {
		return v
	}
	if attrs := strings.TrimSpace(os.Getenv("OTEL_RESOURCE_ATTRIBUTES")); attrs != "" {
		for _, pair := range strings.Split(attrs, ",") {
			parts := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(parts) == 2 && strings.TrimSpace(parts[0]) == "service.name" {
				if v := strings.TrimSpace(parts[1]); v != "" {
					return v
				}
			}
		}
	}
	return defaultServiceName
}

// NewLogger creates a structured JSON slog.Logger with automatic trace,
// correlation, service name, and secret-scrubbing enrichment.
func NewLogger(w io.Writer, serviceName string, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	if strings.TrimSpace(serviceName) == "" {
		serviceName = defaultServiceName
	}
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			return scrubAttr(a)
		},
	}).WithAttrs([]slog.Attr{
		slog.String("service", serviceName),
	})
	return slog.New(&contextHandler{next: base})
}

type contextHandler struct {
	next slog.Handler
}

func (h *contextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *contextHandler) Handle(ctx context.Context, r slog.Record) error {
	present := make(map[string]struct{}, r.NumAttrs())
	sanitized := slog.NewRecord(r.Time, r.Level, ScrubString(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key != "" {
			present[a.Key] = struct{}{}
		}
		sanitized.AddAttrs(scrubAttr(a))
		return true
	})

	var extra []slog.Attr
	addString := func(key, val string) {
		if val == "" {
			return
		}
		if _, exists := present[key]; exists {
			return
		}
		present[key] = struct{}{}
		extra = append(extra, slog.String(key, val))
	}
	addInt64 := func(key string, val int64) {
		if val <= 0 {
			return
		}
		if _, exists := present[key]; exists {
			return
		}
		present[key] = struct{}{}
		extra = append(extra, slog.Int64(key, val))
	}

	corr := CorrelationFromContext(ctx)
	traceID := corr.TraceID
	spanID := corr.SpanID
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		if sc.HasTraceID() {
			traceID = sc.TraceID().String()
		}
		if sc.HasSpanID() {
			spanID = sc.SpanID().String()
		}
	}

	addString("tenant_id", corr.TenantID)
	addString("db_name", corr.DBName)
	addInt64("branch_id", corr.BranchID)
	addInt64("bill_id", corr.BillID)
	addString("event_id", corr.EventID)
	addString("request_id", corr.RequestID)
	addString("trace_id", traceID)
	addString("span_id", spanID)
	addString("user_id", corr.UserID)

	if len(extra) > 0 {
		sanitized.AddAttrs(extra...)
	}
	return h.next.Handle(ctx, sanitized)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	scrubbed := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		scrubbed[i] = scrubAttr(a)
	}
	return &contextHandler{next: h.next.WithAttrs(scrubbed)}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{next: h.next.WithGroup(name)}
}

func scrubAttr(a slog.Attr) slog.Attr {
	if IsSensitiveKey(a.Key) {
		return slog.String(a.Key, redactedValue)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, ScrubString(a.Value.String()))
	case slog.KindGroup:
		group := a.Value.Group()
		out := make([]slog.Attr, len(group))
		for i, ga := range group {
			out[i] = scrubAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			return slog.String(a.Key, ScrubErrorString(err))
		}
	}
	return a
}

func defaultPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

func buildPropagator(raw string) propagation.TextMapPropagator {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultPropagator()
	}
	var propagators []propagation.TextMapPropagator
	explicitNone := false
	for _, token := range strings.Split(trimmed, ",") {
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "":
			continue
		case "tracecontext":
			propagators = append(propagators, propagation.TraceContext{})
		case "baggage":
			propagators = append(propagators, propagation.Baggage{})
		case "none":
			explicitNone = true
		}
	}
	if len(propagators) == 0 {
		if explicitNone {
			return propagation.NewCompositeTextMapPropagator()
		}
		return defaultPropagator()
	}
	return propagation.NewCompositeTextMapPropagator(propagators...)
}

func parseSampler(name, arg string) sdktrace.Sampler {
	ratio := 1.0
	if trimmed := strings.TrimSpace(arg); trimmed != "" {
		if parsed, err := strconv.ParseFloat(trimmed, 64); err == nil && parsed >= 0 && parsed <= 1 {
			ratio = parsed
		}
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	case "", "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	default:
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func buildResource(ctx context.Context, serviceName string) *resource.Resource {
	base, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
		),
	)
	if err != nil {
		base = resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
		)
	}
	envRes, err := resource.New(
		ctx,
		resource.WithFromEnv(),
		resource.WithHost(),
		resource.WithProcessRuntimeName(),
		resource.WithProcessRuntimeVersion(),
	)
	if err != nil && envRes == nil {
		return base
	}
	if envRes != nil {
		if merged, mergeErr := resource.Merge(base, envRes); mergeErr == nil {
			return merged
		}
	}
	return base
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
