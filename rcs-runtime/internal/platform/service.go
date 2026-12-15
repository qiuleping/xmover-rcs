package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

const shutdownTimeout = 10 * time.Second

// Main runs the process entry point and reports startup or shutdown failures.
func Main(service, displayName string) {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("service", service, "displayName", displayName)
	if err := run(service, logger); err != nil {
		logger.Error("service failed", "error", err)
		os.Exit(1)
	}
}

func run(service string, logger *slog.Logger) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	logger = logger.With("siteId", cfg.siteID)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listener, err := net.Listen("tcp", cfg.httpAddr)
	if err != nil {
		return fmt.Errorf("listen on RCS_HTTP_ADDR: %w", err)
	}
	return serve(ctx, service, listener, logger)
}

func serve(ctx context.Context, service string, listener net.Listener, logger *slog.Logger) error {
	var ready atomic.Bool
	server := &http.Server{
		Handler:           healthHandler(service, ready.Load),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	ready.Store(true)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()
	logger.Info("health server listening", "address", listener.Addr().String())

	select {
	case err := <-serveDone:
		return fmt.Errorf("serve health endpoints: %w", err)
	case <-ctx.Done():
		ready.Store(false)
	}

	logger.Info("service stopping")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shutdown health server: %w", err), server.Close())
	}
	if err := <-serveDone; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve health endpoints: %w", err)
	}
	logger.Info("service stopped")
	return nil
}

type healthResponse struct {
	Service string `json:"service"`
	Status  string `json:"status"`
}

func healthHandler(service string, ready func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeHealth(w, http.StatusOK, healthResponse{Service: service, Status: "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			writeHealth(w, http.StatusServiceUnavailable, healthResponse{Service: service, Status: "notReady"})
			return
		}
		writeHealth(w, http.StatusOK, healthResponse{Service: service, Status: "ready"})
	})
	return mux
}

func writeHealth(w http.ResponseWriter, status int, response healthResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response)
}
