package observability

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the daemon's Prometheus metric instruments and dedicated registry.
type Metrics struct {
	Registry *prometheus.Registry

	BillSubmissionsTotal          *prometheus.CounterVec
	BillSubmissionDurationSeconds *prometheus.HistogramVec

	OnboardingAttemptsTotal   *prometheus.CounterVec
	OnboardingDurationSeconds *prometheus.HistogramVec

	APIRequestsTotal          *prometheus.CounterVec
	APIRequestDurationSeconds *prometheus.HistogramVec

	ActiveTenantWorkers prometheus.Gauge
	ActiveBranchWorkers prometheus.Gauge
}

var (
	metricsOnce    sync.Once
	defaultMetrics *Metrics
)

// NewMetrics creates a fresh Prometheus registry with all ZATCA daemon metrics
// registered alongside Go runtime and process collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		Registry: reg,
		BillSubmissionsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "zatca_bill_submissions_total",
				Help: "Total number of ZATCA bill deliveries processed, partitioned by tenant and outcome.",
			},
			[]string{"tenant", "outcome"},
		),
		BillSubmissionDurationSeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "zatca_bill_submission_duration_seconds",
				Help:    "Duration of ZATCA bill processing deliveries in seconds.",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
			},
			[]string{"tenant"},
		),
		OnboardingAttemptsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "zatca_onboarding_attempts_total",
				Help: "Total number of ZATCA branch onboarding attempts, partitioned by tenant and outcome.",
			},
			[]string{"tenant", "outcome"},
		),
		OnboardingDurationSeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "zatca_onboarding_duration_seconds",
				Help:    "Duration of ZATCA branch onboarding runs in seconds.",
				Buckets: []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
			},
			[]string{"tenant"},
		),
		APIRequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "zatca_api_requests_total",
				Help: "Total number of outbound HTTP requests to ZATCA APIs, partitioned by normalized endpoint and status code.",
			},
			[]string{"endpoint", "status_code"},
		),
		APIRequestDurationSeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Name:    "zatca_api_request_duration_seconds",
				Help:    "Duration of outbound HTTP requests to ZATCA APIs in seconds.",
				Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
			},
			[]string{"endpoint"},
		),
		ActiveTenantWorkers: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "zatca_active_tenant_workers",
				Help: "Current number of active tenants managed by the ZATCA daemon.",
			},
		),
		ActiveBranchWorkers: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "zatca_active_branch_workers",
				Help: "Current number of active per-branch ordered workers running in the ZATCA daemon.",
			},
		),
	}

	reg.MustRegister(
		m.BillSubmissionsTotal,
		m.BillSubmissionDurationSeconds,
		m.OnboardingAttemptsTotal,
		m.OnboardingDurationSeconds,
		m.APIRequestsTotal,
		m.APIRequestDurationSeconds,
		m.ActiveTenantWorkers,
		m.ActiveBranchWorkers,
	)
	m.ActiveTenantWorkers.Set(0)
	m.ActiveBranchWorkers.Set(0)
	return m
}

// DefaultMetrics returns the process-wide Prometheus metrics bundle.
func DefaultMetrics() *Metrics {
	metricsOnce.Do(func() {
		defaultMetrics = NewMetrics()
	})
	return defaultMetrics
}

// MetricsHandler returns an http.Handler serving Prometheus exposition format
// for the process-wide metrics registry.
func MetricsHandler() http.Handler {
	m := DefaultMetrics()
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}

// RecordBillSubmission records a processed bill delivery outcome and duration.
func RecordBillSubmission(tenant, outcome string, duration time.Duration) {
	m := DefaultMetrics()
	t := normalizeLabel(tenant)
	o := normalizeLabel(outcome)
	m.BillSubmissionsTotal.WithLabelValues(t, o).Inc()
	if duration >= 0 {
		m.BillSubmissionDurationSeconds.WithLabelValues(t).Observe(duration.Seconds())
	}
}

// RecordOnboardingAttempt records a branch onboarding attempt outcome and duration.
func RecordOnboardingAttempt(tenant, outcome string, duration time.Duration) {
	m := DefaultMetrics()
	t := normalizeLabel(tenant)
	o := normalizeLabel(outcome)
	m.OnboardingAttemptsTotal.WithLabelValues(t, o).Inc()
	if duration >= 0 {
		m.OnboardingDurationSeconds.WithLabelValues(t).Observe(duration.Seconds())
	}
}

// RecordZATCAAPIRequest records an outbound ZATCA HTTP API request metric.
func RecordZATCAAPIRequest(endpoint string, statusCode int, transportErr bool, duration time.Duration) {
	m := DefaultMetrics()
	ep := NormalizeZATCAEndpoint(endpoint)
	code := "error"
	if !transportErr && statusCode > 0 {
		code = strconv.Itoa(statusCode)
	}
	m.APIRequestsTotal.WithLabelValues(ep, code).Inc()
	if duration >= 0 {
		m.APIRequestDurationSeconds.WithLabelValues(ep).Observe(duration.Seconds())
	}
}

// SetActiveTenantWorkers updates the active tenant worker gauge.
func SetActiveTenantWorkers(count int) {
	if count < 0 {
		count = 0
	}
	DefaultMetrics().ActiveTenantWorkers.Set(float64(count))
}

// SetActiveBranchWorkers updates the active branch worker gauge.
func SetActiveBranchWorkers(count int) {
	if count < 0 {
		count = 0
	}
	DefaultMetrics().ActiveBranchWorkers.Set(float64(count))
}

// NormalizeZATCAEndpoint maps a ZATCA API URL path to a fixed low-cardinality
// endpoint label.
func NormalizeZATCAEndpoint(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	switch {
	case strings.HasSuffix(p, "/invoices/reporting/single"):
		return "/invoices/reporting/single"
	case strings.HasSuffix(p, "/invoices/clearance/single"):
		return "/invoices/clearance/single"
	case strings.HasSuffix(p, "/compliance/invoices"):
		return "/compliance/invoices"
	case strings.HasSuffix(p, "/production/csids"):
		return "/production/csids"
	case strings.HasSuffix(p, "/compliance"):
		return "/compliance"
	default:
		return "other"
	}
}

func normalizeLabel(value string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return "unknown"
	}
	return v
}
