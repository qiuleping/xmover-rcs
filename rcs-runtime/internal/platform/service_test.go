package platform

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthHandler(t *testing.T) {
	for _, check := range []struct {
		path       string
		ready      bool
		wantCode   int
		wantStatus string
	}{
		{"/healthz", false, http.StatusOK, "ok"},
		{"/readyz", true, http.StatusOK, "ready"},
		{"/readyz", false, http.StatusServiceUnavailable, "notReady"},
	} {
		response := httptest.NewRecorder()
		handler := healthHandler("rcs-core", func() bool { return check.ready })
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, check.path, nil))
		var result healthResponse
		err := json.Unmarshal(response.Body.Bytes(), &result)
		if err != nil || response.Code != check.wantCode || result.Service != "rcs-core" || result.Status != check.wantStatus {
			t.Errorf("%s with readiness %t: got HTTP %d, %q, error %v", check.path, check.ready, response.Code, response.Body, err)
		}
	}
}

func TestServerStopsOnCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	stopped := make(chan error, 1)
	go func() {
		stopped <- serve(ctx, "rcs-core", listener, logger)
	}()

	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	response, err := client.Get("http://" + listener.Addr().String() + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 before shutdown, got %d", response.StatusCode)
	}

	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop after cancellation")
	}
}
