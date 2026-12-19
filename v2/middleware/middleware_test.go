package middleware

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
