package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestRouter() http.Handler {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return newRouter(logger, nil, nil)
}

func TestHealthReadyAndMetricsEndpoints(t *testing.T) {
	h := newTestRouter()

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/healthz", `"ok"`},
		{"/readyz", `"ready"`},
		{"/metrics", "telemetry_http_requests_total"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d", tc.path, w.Code)
		}
		if !bytes.Contains(w.Body.Bytes(), []byte(tc.want)) {
			t.Fatalf("%s: expected body to contain %s, got %s", tc.path, tc.want, w.Body.String())
		}
	}
}

func TestEventsAPIRoutesAndValidation(t *testing.T) {
	h := newTestRouter()

	// 1. Valid POST -> 201 Created
	body := `{"device_id":"sensor-01","event_type":"temp","payload":"22.5C"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/events", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("valid POST: expected 201, got %d (%s)", w.Code, w.Body.String())
	}
	var got TelemetryEvent
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.DeviceID != "sensor-01" || got.EventType != "temp" {
		t.Fatalf("unexpected event payload: %+v", got)
	}

	// 2. Invalid POST (missing device_id) -> 400 Bad Request
	req = httptest.NewRequest(http.MethodPost, "/api/v1/events", strings.NewReader(`{"event_type":"temp"}`))
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing device_id: expected 400, got %d", w.Code)
	}

	// 3. GET -> 200 empty array when no DB configured
	req = httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: expected 200, got %d", w.Code)
	}

	// 4. Unsupported HTTP method -> 405
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/events", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: expected 405, got %d", w.Code)
	}
}
