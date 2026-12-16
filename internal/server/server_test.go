package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Khaym03/falatracker/internal/order"
	"github.com/Khaym03/falatracker/internal/tracker"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newTestServer(t *testing.T, stop func()) (*Server, *order.MemoryStore, *tracker.HealthMonitor) {
	t.Helper()
	store := order.NewMemoryStore()
	for _, r := range []order.Record{
		{OrderNumber: "1", Status: order.StatusReady, BillingDate: "2026-11-03"},
		{OrderNumber: "2", Status: order.StatusLoaded, BillingDate: "2026-11-01"},
		{OrderNumber: "3", Status: order.StatusReady, BillingDate: "2026-12-01"},
		{OrderNumber: "4", Status: order.StatusRejected, BillingDate: "2026-11-03"},
	} {
		if err := store.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	if stop == nil {
		stop = func() {}
	}
	health := tracker.NewHealthMonitor(2, time.Hour)
	health.RecordSuccess()
	return New(":0", store, health, stop, discard()), store, health
}

func do(t *testing.T, s *Server, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestHealth(t *testing.T) {
	s, _, health := newTestServer(t, nil)

	for _, target := range []string{"/", "/health"} {
		rec := do(t, s, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", target, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("GET %s: Content-Type = %q, want application/json", target, ct)
		}
		var body tracker.Health
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != tracker.StateOK || !body.Healthy || body.AlertNeeded {
			t.Errorf("GET %s: body = %q", target, rec.Body.String())
		}
	}

	// Reaching unhealthy threshold returns 503 with alert_needed=true.
	health.RecordFailure(errors.New("boom 1"))
	if rec := do(t, s, http.MethodGet, "/"); rec.Code != http.StatusOK {
		t.Errorf("degraded status = %d, want 200", rec.Code)
	}
	health.RecordFailure(errors.New("boom 2"))

	rec := do(t, s, http.MethodGet, "/health")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy status = %d, want 503", rec.Code)
	}
	var unhealthy tracker.Health
	if err := json.Unmarshal(rec.Body.Bytes(), &unhealthy); err != nil {
		t.Fatal(err)
	}
	if unhealthy.Status != tracker.StateUnhealthy || unhealthy.Healthy || !unhealthy.AlertNeeded || unhealthy.LastError != "boom 2" {
		t.Errorf("unhealthy body = %+v", unhealthy)
	}

	// PAD acknowledges the alert -> 200 OK with alert_needed=false; GET / stays 503 until recovery.
	ack := do(t, s, http.MethodPost, "/health/ack")
	if ack.Code != http.StatusOK {
		t.Fatalf("POST /health/ack status = %d, want 200", ack.Code)
	}
	var acked tracker.Health
	if err := json.Unmarshal(ack.Body.Bytes(), &acked); err != nil || acked.AlertNeeded {
		t.Errorf("ack body = %q, want alert_needed=false", ack.Body.String())
	}

	afterAck := do(t, s, http.MethodGet, "/")
	if afterAck.Code != http.StatusServiceUnavailable {
		t.Errorf("GET / after ack status = %d, want 503", afterAck.Code)
	}
	var afterBody tracker.Health
	if err := json.Unmarshal(afterAck.Body.Bytes(), &afterBody); err != nil || afterBody.AlertNeeded {
		t.Errorf("GET / after ack body = %q, want alert_needed=false", afterAck.Body.String())
	}

	// Unknown route must not match GET /{$}.
	if rec := do(t, s, http.MethodGet, "/unknown"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /unknown status = %d, want 404", rec.Code)
	}
}

func TestListOrders(t *testing.T) {
	s, _, _ := newTestServer(t, nil)

	tests := []struct {
		target string
		want   []string
	}{
		{"/orders", []string{"1", "2", "3", "4"}},
		{"/orders?status=ready", []string{"1", "3"}},
		{"/orders?status=loaded", []string{"2"}},
		{"/orders?status=rejected", []string{"4"}},
	}
	for _, tt := range tests {
		rec := do(t, s, http.MethodGet, tt.target)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", tt.target, rec.Code)
		}
		var got []order.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v", tt.target, err)
		}
		if fmt.Sprint(numbers(got)) != fmt.Sprint(tt.want) {
			t.Errorf("%s = %v, want %v", tt.target, numbers(got), tt.want)
		}
	}
}

func TestListOrdersEmptyIsAnArray(t *testing.T) {
	s := New(":0", order.NewMemoryStore(), nil, func() {}, discard())
	rec := do(t, s, http.MethodGet, "/orders")
	if body := rec.Body.String(); body != "[]\n" {
		t.Errorf("body = %q, want an empty JSON array", body)
	}
}

func TestListOrdersInvalidStatus(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	if rec := do(t, s, http.MethodGet, "/orders?status=done"); rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestOrderLoaded(t *testing.T) {
	s, store, _ := newTestServer(t, nil)

	rec := do(t, s, http.MethodPost, "/orders/1/loaded")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	var got order.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != order.StatusLoaded || got.LoadedAt == nil {
		t.Errorf("record = %+v", got)
	}
	if len(store.List(order.StatusReady)) != 1 {
		t.Error("order 1 should no longer be ready")
	}

	if rec := do(t, s, http.MethodPost, "/orders/404/loaded"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown order: status = %d, want 404", rec.Code)
	}
	do(t, s, http.MethodGet, "/orders/3/loaded")
	if got := numbers(store.List(order.StatusReady)); fmt.Sprint(got) != "[3]" {
		t.Errorf("GET must not mark orders as loaded; ready = %v", got)
	}
}

func TestShutdownEndpoint(t *testing.T) {
	stopped := false
	s, _, _ := newTestServer(t, func() { stopped = true })

	if rec := do(t, s, http.MethodGet, "/shutdown"); stopped {
		t.Errorf("GET /shutdown must not stop the app (status %d)", rec.Code)
	}
	if rec := do(t, s, http.MethodPost, "/shutdown"); rec.Code != http.StatusOK || !stopped {
		t.Errorf("POST /shutdown: status = %d, stopped = %v", rec.Code, stopped)
	}
}

func TestStartAndShutdown(t *testing.T) {
	addr := freeAddr(t)
	s := New(addr, order.NewMemoryStore(), nil, func() {}, discard())
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	resp, err := http.Get(fmt.Sprintf("http://%s/", addr))
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestStartFailsWhenAddressInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s := New(ln.Addr().String(), order.NewMemoryStore(), nil, func() {}, discard())
	if err := s.Start(); err == nil {
		t.Fatal("expected an error for an address already in use")
	}
}

func numbers(rs []order.Record) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.OrderNumber
	}
	return out
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}
