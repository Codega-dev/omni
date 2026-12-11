package observability

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
)

// Observer bundles the process's structured logger and metric registry. One
// is built at startup with New and shared by every request.
type Observer struct {
	Logger  *slog.Logger
	Metrics *Registry
}

// New builds an Observer: a JSON slog logger at the given level writing to w,
// and a fresh metric registry.
func New(w io.Writer, level slog.Level) *Observer {
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	return &Observer{
		Logger:  slog.New(handler),
		Metrics: NewRegistry(),
	}
}

// HTTPMiddleware wraps next so every request opens a span named name, is
// counted (<name>_requests_total, <name>_errors_total on a 5xx), and is
// logged with its method, path, status, and trace id.
func (o *Observer) HTTPMiddleware(name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, span := o.Start(r.Context(), name)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(sw, r.WithContext(ctx))

		span.End()
		o.Metrics.Counter(name + "_requests_total").Inc()
		if sw.status >= 500 {
			o.Metrics.Counter(name + "_errors_total").Inc()
		}
		if sw.status == http.StatusTooManyRequests {
			o.Metrics.Counter(name + "_ratelimited_total").Inc()
		}
		o.Logger.Info("http",
			"method", r.Method, "path", r.URL.Path,
			"status", sw.status, "trace", TraceID(ctx))
	})
}

// statusWriter wraps an http.ResponseWriter to record the status code. It
// forwards Hijack and Flush so wrapped WebSocket and streaming handlers
// (the GraphQL subscription transport) keep working.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sw *statusWriter) WriteHeader(code int) {
	if !sw.wroteHeader {
		sw.status = code
		sw.wroteHeader = true
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(b []byte) (int, error) {
	sw.wroteHeader = true // an implicit 200
	return sw.ResponseWriter.Write(b)
}

func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := sw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("observability: ResponseWriter is not a Hijacker")
	}
	return hj.Hijack()
}

func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
