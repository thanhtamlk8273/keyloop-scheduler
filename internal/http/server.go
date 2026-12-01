// Package httpapi exposes the booking service as a REST API (D14) with request IDs,
// structured access logs, Prometheus metrics and OpenTelemetry tracing (D15).
package httpapi

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"keyloop-scheduler/internal/booking"
	"keyloop-scheduler/internal/observability"
)

// Pinger checks the database for readiness.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Server wires the HTTP routes.
type Server struct {
	svc            *booking.Service
	db             Pinger
	metrics        *observability.Metrics
	log            *slog.Logger
	requestTimeout time.Duration
	openAPI        []byte
	demo           fs.FS
}

// Config for the HTTP server.
type Config struct {
	Service        *booking.Service
	DB             Pinger
	Metrics        *observability.Metrics
	Logger         *slog.Logger
	RequestTimeout time.Duration // per-request deadline passed down to every DB call (D18)
	OpenAPI        []byte        // served at /openapi.yaml and rendered at /docs
	Demo           fs.FS         // demo client served at /demo/ (D10); may be nil
}

// New builds a Server.
func New(c Config) *Server {
	if c.RequestTimeout == 0 {
		c.RequestTimeout = 10 * time.Second
	}
	return &Server{svc: c.Service, db: c.DB, metrics: c.Metrics, log: c.Logger,
		requestTimeout: c.RequestTimeout, openAPI: c.OpenAPI, demo: c.Demo}
}

// Handler returns the full HTTP handler with middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// API (D14)
	s.handle(mux, "POST /api/v1/appointments", s.createAppointment)
	s.handle(mux, "GET /api/v1/appointments/{id}", s.getAppointment)
	s.handle(mux, "POST /api/v1/appointments/{id}/cancel", s.cancelAppointment)
	s.handle(mux, "GET /api/v1/dealerships", s.listDealerships)
	s.handle(mux, "GET /api/v1/dealerships/{id}/service-types", s.listServiceTypes)
	s.handle(mux, "GET /api/v1/dealerships/{id}/availability", s.availability)
	s.handle(mux, "GET /api/v1/dealerships/{id}/appointments", s.dayAppointments)
	s.handle(mux, "GET /api/v1/customers/{id}/vehicles", s.listVehicles)

	// Ops (unversioned)
	s.handle(mux, "GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.handle(mux, "GET /readyz", s.readyz)
	s.handle(mux, "GET /metrics", promhttp.HandlerFor(s.metrics.Registry, promhttp.HandlerOpts{}).ServeHTTP)
	s.handle(mux, "GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(s.openAPI)
	})
	s.handle(mux, "GET /docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(swaggerUI))
	})
	if s.demo != nil {
		s.handle(mux, "GET /demo/", http.StripPrefix("/demo/", http.FileServerFS(s.demo)).ServeHTTP)
		s.handle(mux, "GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/demo/", http.StatusFound)
		})
	}

	// Outermost first: recover → request ID → tracing → access log + metrics → handler.
	var h http.Handler = mux
	h = s.accessLog(h)
	// otelhttp's default naming renames the span to the matched route pattern after routing.
	// Don't override it with a formatter built on r.URL.Path: IDs in span names break grouping.
	h = otelhttp.NewHandler(h, "http.server")
	h = s.requestID(h)
	h = s.recoverer(h)
	return h
}

// handle registers a handler with the per-request timeout. Logs and metrics read the matched
// route pattern from r.Pattern in accessLog (the pattern, not the raw path, keeps labels bounded).
func (s *Server) handle(mux *http.ServeMux, pattern string, h http.HandlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
		defer cancel()
		h(w, r.WithContext(ctx))
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": "database unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

const swaggerUI = `<!doctype html>
<html><head><meta charset="utf-8"><title>Service Scheduler API</title>
<link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="ui"></div>
<script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>SwaggerUIBundle({url: "/openapi.yaml", dom_id: "#ui"});</script>
</body></html>`
