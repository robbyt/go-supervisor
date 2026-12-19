package middleware

import (
	"bufio"
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type testHijacker struct{ rw *bufio.ReadWriter }

func (h testHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, h.rw, nil
}

func TestOptionalInterfaces(t *testing.T) {
	for _, tc := range []struct {
		name          string
		flush, hijack bool
	}{
		{"plain", false, false},
		{"flush", true, false},
		{"hijack", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			hijacker := testHijacker{new(bufio.ReadWriter)}
			var dst http.ResponseWriter = struct{ http.ResponseWriter }{rec}
			switch {
			case tc.flush && tc.hijack:
				dst = struct {
					*httptest.ResponseRecorder
					http.Hijacker
				}{rec, hijacker}
			case tc.flush:
				dst = rec
			case tc.hijack:
				dst = struct {
					http.ResponseWriter
					http.Hijacker
				}{rec, hijacker}
			}
			var log bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				f, flush := w.(http.Flusher)
				h, hijack := w.(http.Hijacker)
				if flush != tc.flush || hijack != tc.hijack {
					t.Fatalf("Flusher=%t Hijacker=%t", flush, hijack)
				}
				if flush {
					f.Flush()
					w.WriteHeader(http.StatusTeapot)
					if !rec.Flushed {
						t.Fatal("flush did not reach the underlying writer")
					}
				}
				if hijack {
					if _, rw, err := h.Hijack(); err != nil || rw != hijacker.rw {
						t.Fatalf("hijack returned %p, %v", rw, err)
					}
				}
			})
			Log(logger, Recover(logger, handler)).ServeHTTP(dst, httptest.NewRequest("GET", "/", nil))
			if tc.flush && !strings.Contains(log.String(), "status=200") {
				t.Fatal(log.String())
			}
		})
	}
}

func TestPanicAfterHijack(t *testing.T) {
	rec := httptest.NewRecorder()
	dst := struct {
		http.ResponseWriter
		http.Hijacker
	}{rec, testHijacker{}}
	defer func() {
		if recover() != http.ErrAbortHandler || rec.Body.Len() != 0 { //nolint:errorlint // net/http expects the exact sentinel.
			t.Fatal("must not write an error to a hijacked connection")
		}
	}()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Fatal(err)
		}
		panic("after hijack")
	})
	Recover(slog.Default(), Log(slog.Default(), handler)).ServeHTTP(dst, httptest.NewRequest("GET", "/", nil))
}

func TestIndependentHandlers(t *testing.T) {
	headers := Headers{Set: http.Header{"Content-Type": {"application/json"}}, Add: http.Header{"X-Tag": {"extra"}}}
	mux := http.NewServeMux()
	for _, path := range []string{"/a", "/b"} {
		mux.Handle(path, Security(headers.Response(headers.Request(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Path", path)
			if r.Header.Get("X-Tag") != "extra" {
				t.Error("request header missing")
			}
		})))))
	}
	for _, path := range []string{"/a", "/b"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", path, nil)
			mux.ServeHTTP(rec, req)
			if req.Header.Get("X-Tag") != "" || rec.Header().Get("X-Path") != path || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("X-Frame-Options") != "DENY" {
				t.Fatal(rec.Header())
			}
		})
	}
}

func TestPanicAndLog(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))
	rec := httptest.NewRecorder()
	Log(logger, Recover(logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("oops") }))).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || !strings.Contains(log.String(), "status=500") {
		t.Fatal(log.String())
	}
}

func TestCommittedPanic(t *testing.T) {
	defer func() {
		if recover() != http.ErrAbortHandler { //nolint:errorlint // net/http expects the exact sentinel.
			t.Error("partial response should abort")
		}
	}()
	Recover(slog.Default(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatal(err)
		}
		panic("late")
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
}
