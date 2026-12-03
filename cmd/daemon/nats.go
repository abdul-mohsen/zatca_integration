package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/queue"
)

type natsRuntime struct {
	conn          *nats.Conn
	server        *server.Server
	monitorServer *http.Server
}

func openNATS(cfg config.NATSConfig, monitorPassword string, readiness func(context.Context) daemonReadinessReport) (*natsRuntime, error) {
	return openNATSWithMetrics(cfg, monitorPassword, os.Getenv("METRICS_TOKEN"), readiness)
}

func openNATSWithMetrics(cfg config.NATSConfig, monitorPassword, metricsToken string, readiness func(context.Context) daemonReadinessReport) (*natsRuntime, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	mode, _ := config.ParseNATSMode(string(cfg.Mode))
	if mode == config.NATSExternal {
		connectOptions, err := natsConnectOptions(cfg, cfg.URL)
		if err != nil {
			return nil, err
		}
		conn, err := nats.Connect(cfg.URL, connectOptions...)
		if err != nil {
			return nil, fmt.Errorf("connect to external NATS: %w", err)
		}
		var monitorServer *http.Server
		if cfg.MonitorPort > 0 {
			if monitorPassword == "" && strings.TrimSpace(metricsToken) == "" {
				conn.Close()
				return nil, fmt.Errorf("monitor password or METRICS_TOKEN is required when monitoring is enabled")
			}
			monitorServer = startMonitorServer(cfg, newMonitorMux(readiness, http.NotFoundHandler(), monitorPassword, metricsToken, observability.MetricsHandler()))
		}
		return &natsRuntime{conn: conn, monitorServer: monitorServer}, nil
	}

	opts := &server.Options{
		Port:      cfg.Port,
		JetStream: true,
		StoreDir:  cfg.DataDir,
		NoLog:     true,
		NoSigs:    true,
	}
	if cfg.Username != "" {
		opts.Users = []*server.User{{
			Username: cfg.Username,
			Password: cfg.Password,
		}}
	}
	tlsEnabled := strings.TrimSpace(cfg.TLSCertFile) != ""
	if tlsEnabled {
		opts.TLS = true
		opts.TLSCert = cfg.TLSCertFile
		opts.TLSKey = cfg.TLSKeyFile
	}
	var monitorServer *http.Server
	if cfg.MonitorPort > 0 {
		if monitorPassword == "" {
			return nil, fmt.Errorf("monitor password is required when NATS monitoring is enabled")
		}
		internalPort := cfg.MonitorPort + 10000
		opts.HTTPHost = "127.0.0.1"
		opts.HTTPPort = internalPort
		target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", internalPort))
		proxy := httputil.NewSingleHostReverseProxy(target)
		mux := newMonitorMux(readiness, proxy, monitorPassword, metricsToken, observability.MetricsHandler())
		monitorServer = startMonitorServer(cfg, mux)
	}
	ns, err := server.NewServer(opts)
	if err != nil {
		shutdownHTTPServer(monitorServer)
		return nil, fmt.Errorf("create embedded NATS: %w", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		ns.Shutdown()
		shutdownHTTPServer(monitorServer)
		return nil, fmt.Errorf("embedded NATS was not ready")
	}
	clientURL := ns.ClientURL()
	if tlsEnabled {
		parsed, err := url.Parse(clientURL)
		if err != nil {
			ns.Shutdown()
			shutdownHTTPServer(monitorServer)
			return nil, fmt.Errorf("build embedded NATS TLS URL: %w", err)
		}
		parsed.Scheme = "tls"
		clientURL = parsed.String()
	}
	connectOptions, err := natsConnectOptions(cfg, clientURL)
	if err != nil {
		ns.Shutdown()
		shutdownHTTPServer(monitorServer)
		return nil, err
	}
	conn, err := nats.Connect(clientURL, connectOptions...)
	if err != nil {
		ns.Shutdown()
		shutdownHTTPServer(monitorServer)
		return nil, fmt.Errorf("connect to embedded NATS: %w", err)
	}
	return &natsRuntime{conn: conn, server: ns, monitorServer: monitorServer}, nil
}

func startMonitorServer(cfg config.NATSConfig, handler http.Handler) *http.Server {
	monitorServer := &http.Server{
		Addr:              net.JoinHostPort(monitorListenHost(cfg), strconv.Itoa(cfg.MonitorPort)),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		var err error
		if strings.TrimSpace(cfg.MonitorTLSCertFile) != "" {
			err = monitorServer.ListenAndServeTLS(cfg.MonitorTLSCertFile, cfg.MonitorTLSKeyFile)
		} else {
			err = monitorServer.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			slog.Warn("NATS monitoring server stopped with error",
				"step", "monitor_server",
				"status", "error",
				"error", observability.ScrubErrorString(err),
			)
		}
	}()
	return monitorServer
}

func shutdownHTTPServer(srv *http.Server) {
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

func newMonitorMux(
	readiness func(context.Context) daemonReadinessReport,
	next http.Handler,
	monitorPassword string,
	metricsToken string,
	metricsHandler http.Handler,
) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	if metricsHandler == nil {
		metricsHandler = observability.MetricsHandler()
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", metricsAuth(metricsHandler, metricsToken, monitorPassword))
	if monitorPassword != "" {
		mux.Handle("/", basicAuth(daemonMonitorHandler(readiness, next), monitorPassword))
	} else {
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}))
	}
	return mux
}

// metricsAuth protects GET/HEAD /metrics with constant-time Bearer METRICS_TOKEN
// authentication when configured, falling back to constant-time Basic Auth with
// monitorPassword otherwise, and failing closed if neither is configured.
func metricsAuth(next http.Handler, metricsToken, monitorPassword string) http.Handler {
	token := strings.TrimSpace(metricsToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" {
			auth := r.Header.Get("Authorization")
			const bearerPrefix = "Bearer "
			if len(auth) > len(bearerPrefix) && strings.EqualFold(auth[:len(bearerPrefix)], bearerPrefix) {
				given := auth[len(bearerPrefix):]
				if subtle.ConstantTimeCompare([]byte(given), []byte(token)) == 1 {
					if r.Method != http.MethodGet && r.Method != http.MethodHead {
						http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
						return
					}
					next.ServeHTTP(w, r)
					return
				}
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="ZATCA Metrics"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if monitorPassword != "" {
			_, pass, ok := r.BasicAuth()
			if ok && subtle.ConstantTimeCompare([]byte(pass), []byte(monitorPassword)) == 1 {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="NATS Monitoring"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	})
}

func daemonMonitorHandler(readiness func(context.Context) daemonReadinessReport, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if readiness != nil && r.URL.Path == "/healthz" {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			report := readiness(ctx)
			status := http.StatusOK
			if !report.Ready {
				status = http.StatusServiceUnavailable
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(report)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func monitorListenHost(cfg config.NATSConfig) string {
	host := strings.TrimSpace(cfg.MonitorHost)
	if host == "" {
		return "127.0.0.1"
	}
	return host
}

func natsAuthOptions(cfg config.NATSConfig) []nats.Option {
	if cfg.Username == "" {
		return nil
	}
	return []nats.Option{nats.UserInfo(cfg.Username, cfg.Password)}
}

func natsConnectOptions(cfg config.NATSConfig, endpoint string) ([]nats.Option, error) {
	options := natsAuthOptions(cfg)
	tlsOptions, err := natsTLSOptions(cfg, endpoint)
	if err != nil {
		return nil, err
	}
	return append(options, tlsOptions...), nil
}

func natsTLSOptions(cfg config.NATSConfig, endpoint string) ([]nats.Option, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse NATS endpoint for TLS: %w", err)
	}
	tlsEnabled := parsed.Scheme == "tls" ||
		strings.TrimSpace(cfg.TLSCertFile) != "" ||
		strings.TrimSpace(cfg.TLSCAFile) != ""
	if !tlsEnabled {
		return nil, nil
	}

	serverName := strings.TrimSpace(cfg.TLSServerName)
	if serverName == "" {
		serverName = parsed.Hostname()
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: serverName,
	}
	if cfg.TLSCAFile != "" {
		caPEM, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("read NATS TLS CA file: %w", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("NATS TLS CA file does not contain a certificate")
		}
		tlsConfig.RootCAs = roots
	}
	if cfg.TLSCertFile != "" {
		certificate, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load NATS TLS certificate: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{certificate}
	}
	return []nats.Option{nats.Secure(tlsConfig)}, nil
}

func (r *natsRuntime) close() {
	if r == nil {
		return
	}
	shutdownHTTPServer(r.monitorServer)
	if r.conn != nil {
		_ = r.conn.Drain()
		r.conn.Close()
	}
	if r.server != nil {
		r.server.Shutdown()
		r.server.WaitForShutdown()
	}
}

func ensureStream(js nats.JetStreamContext, mode config.NATSMode) error {
	info, err := js.StreamInfo(queue.StreamName)
	if err != nil {
		if mode == config.NATSEmbedded {
			_, err = js.AddStream(&nats.StreamConfig{
				Name:      queue.StreamName,
				Subjects:  []string{queue.SubjectAll},
				Retention: nats.WorkQueuePolicy,
				Storage:   nats.FileStorage,
				MaxAge:    7 * 24 * time.Hour,
			})
			if err != nil {
				return fmt.Errorf("create embedded ZATCA stream: %w", err)
			}
			return nil
		}
		return fmt.Errorf("shared NATS stream %q is unavailable: %w", queue.StreamName, err)
	}
	if info == nil {
		return fmt.Errorf("NATS returned no stream info for %q", queue.StreamName)
	}
	if info.Config.Retention != nats.WorkQueuePolicy {
		return fmt.Errorf("NATS stream %q must use work-queue retention", queue.StreamName)
	}
	for _, subject := range info.Config.Subjects {
		if subject == queue.SubjectAll {
			return nil
		}
	}
	return fmt.Errorf("NATS stream %q does not cover %q", queue.StreamName, queue.SubjectAll)
}
