// Package middleware provides optional net/http wrappers. They work with any
// http.Handler and have no dependency on the supervisor.
package middleware

import (
	"bufio"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Headers applies changes in remove, set, add order. Treat the configuration
// as immutable after wrapping a handler.
type Headers struct {
	Remove []string
	Set    http.Header
	Add    http.Header
}

func (h Headers) apply(dst http.Header) {
	for _, name := range h.Remove {
		dst.Del(name)
	}
	for name, values := range h.Set {
		dst.Del(name)
		for _, value := range values {
			dst.Add(name, value)
		}
	}
	for name, values := range h.Add {
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func (h Headers) Request(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := r.Clone(r.Context())
		h.apply(req.Header)
		next.ServeHTTP(w, req)
	})
}

func (h Headers) Response(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.apply(w.Header())
		next.ServeHTTP(w, r)
	})
}

// Security sets conservative response headers before the handler runs.
func Security(next http.Handler) http.Handler {
	return Headers{Set: http.Header{
		"X-Content-Type-Options": {"nosniff"},
		"X-Frame-Options":        {"DENY"},
		"Referrer-Policy":        {"strict-origin-when-cross-origin"},
	}}.Response(next)
}

type response struct {
	http.ResponseWriter
	status   int
	size     int
	hijacked bool
}

func (w *response) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *response) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.ResponseWriter.WriteHeader(code)
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.status = code
	}
}

func (w *response) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.size += n
	return n, err
}

func (w *response) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil && w.status == 0 {
		w.status = http.StatusOK
	}
	return err
}

// Handlers may test for these interfaces directly. Expose only the ones
// implemented by the wrapped writer, even when Log and Recover are nested.
func (w *response) writer() http.ResponseWriter {
	_, flush := w.ResponseWriter.(http.Flusher)
	_, hijack := w.ResponseWriter.(http.Hijacker)
	switch {
	case flush && hijack:
		return optionalWriter{w}
	case flush:
		return struct {
			*response
			http.Flusher
		}{w, optionalWriter{w}}
	case hijack:
		return struct {
			*response
			http.Hijacker
		}{w, optionalWriter{w}}
	default:
		return w
	}
}

type optionalWriter struct{ *response }

func (w optionalWriter) Flush() {
	w.FlushError() //nolint:errcheck // http.Flusher has no error return.
}

func (w optionalWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

// Log records response status, byte count and latency.
func Log(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &response{ResponseWriter: w}
		next.ServeHTTP(rw.writer(), r)
		if rw.status == 0 && !rw.hijacked {
			rw.status = http.StatusOK
		}
		logger.InfoContext(r.Context(), "request", "method", r.Method, "path", r.URL.Path, "status", rw.status, "bytes", rw.size, "duration", time.Since(start))
	})
}

// Recover turns panics into 500 responses. After the response has started,
// let net/http abort the connection so partial output cannot appear complete.
func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &response{ResponseWriter: w}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler { //nolint:errorlint // net/http compares this panic sentinel by identity.
					panic(v)
				}
				logger.ErrorContext(r.Context(), "handler panic", "error", v)
				if rw.status != 0 || rw.hijacked {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(rw.writer(), r)
	})
}
