// Package server runs the Next Moca Runtime Defense Envoy External Processing
// server. It is the stable entry point for programs that embed the bridge:
//
//	cfg, err := server.LoadConfig(os.Getenv)
//	if err != nil {
//		log.Fatal(err)
//	}
//	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
//	defer stop()
//	if err := server.Run(ctx, cfg); err != nil {
//		log.Fatal(err)
//	}
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"

	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/extproc"
	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/metrics"
	"github.com/nextmoca/envoy-nextmoca-runtime-defense/internal/nextmoca"
)

// Defaults applied by LoadConfig and by Run for unset fields.
const (
	DefaultListenAddress    = ":9002"
	DefaultHealthAddress    = ":8080"
	DefaultEndpoint         = "https://api.nextmoca.com"
	DefaultMode             = "shadow"
	DefaultRequestAdapter   = "auto"
	DefaultUnsupportedShape = "pass"
	DefaultOnSelectionError = "pass"
	DefaultOperatingPoint   = "np-2026-10-r8"
	DefaultMaxContextTokens = 8192
	DefaultCapacityTokens   = 128000
	DefaultTimeout          = 3 * time.Second
	DefaultBreakerFailures  = 3
	DefaultBreakerCooldown  = 30 * time.Second

	shutdownTimeout = 5 * time.Second
)

var (
	modes          = []string{"shadow", "active", "quarantine", "enforce"}
	adapters       = []string{"auto", "openai_chat", "openai_responses", "anthropic_messages", "gemini_generate_content"}
	failureActions = []string{"pass", "block"}
)

// Config is the complete bridge configuration. Zero values take the defaults
// above, except APIKey, which is required. The fields map one to one to the
// NEXTMOCA_* environment variables read by LoadConfig.
type Config struct {
	// ListenAddress is the gRPC ExternalProcessor listener (NEXTMOCA_EXTPROC_LISTEN_ADDRESS).
	ListenAddress string
	// HealthAddress serves /healthz and /metrics (NEXTMOCA_HEALTH_LISTEN_ADDRESS).
	// Run starts no health server when it is empty.
	HealthAddress string

	APIKey           string        // NEXTMOCA_API_KEY, required
	Endpoint         string        // NEXTMOCA_ENDPOINT
	Mode             string        // NEXTMOCA_MODE: shadow, active, quarantine or enforce
	RequestAdapter   string        // NEXTMOCA_REQUEST_ADAPTER
	UnsupportedShape string        // NEXTMOCA_UNSUPPORTED_SHAPE: pass or block
	OnSelectionError string        // NEXTMOCA_ON_SELECTION_ERROR: pass or block
	OperatingPoint   string        // NEXTMOCA_OPERATING_POINT
	MaxContextTokens int           // NEXTMOCA_MAX_CONTEXT_TOKENS
	CapacityTokens   int           // NEXTMOCA_CAPACITY_TOKENS
	Timeout          time.Duration // NEXTMOCA_TIMEOUT, one hosted request deadline
	BreakerFailures  int           // NEXTMOCA_BREAKER_FAILURES
	BreakerCooldown  time.Duration // NEXTMOCA_BREAKER_COOLDOWN
}

// LoadConfig reads the NEXTMOCA_* settings through getenv, usually os.Getenv,
// and applies the defaults. ListenAddress and HealthAddress default to
// DefaultListenAddress and DefaultHealthAddress.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, errors.New("getenv is required")
	}
	cfg := Config{
		ListenAddress:    env(getenv, "NEXTMOCA_EXTPROC_LISTEN_ADDRESS", DefaultListenAddress),
		HealthAddress:    env(getenv, "NEXTMOCA_HEALTH_LISTEN_ADDRESS", DefaultHealthAddress),
		APIKey:           strings.TrimSpace(getenv("NEXTMOCA_API_KEY")),
		Endpoint:         env(getenv, "NEXTMOCA_ENDPOINT", DefaultEndpoint),
		Mode:             env(getenv, "NEXTMOCA_MODE", DefaultMode),
		RequestAdapter:   env(getenv, "NEXTMOCA_REQUEST_ADAPTER", DefaultRequestAdapter),
		UnsupportedShape: env(getenv, "NEXTMOCA_UNSUPPORTED_SHAPE", DefaultUnsupportedShape),
		OnSelectionError: env(getenv, "NEXTMOCA_ON_SELECTION_ERROR", DefaultOnSelectionError),
		OperatingPoint:   env(getenv, "NEXTMOCA_OPERATING_POINT", DefaultOperatingPoint),
	}
	var err error
	if cfg.MaxContextTokens, err = intEnv(getenv, "NEXTMOCA_MAX_CONTEXT_TOKENS", DefaultMaxContextTokens); err != nil {
		return Config{}, err
	}
	if cfg.CapacityTokens, err = intEnv(getenv, "NEXTMOCA_CAPACITY_TOKENS", DefaultCapacityTokens); err != nil {
		return Config{}, err
	}
	if cfg.BreakerFailures, err = intEnv(getenv, "NEXTMOCA_BREAKER_FAILURES", DefaultBreakerFailures); err != nil {
		return Config{}, err
	}
	if cfg.Timeout, err = durationEnv(getenv, "NEXTMOCA_TIMEOUT", DefaultTimeout); err != nil {
		return Config{}, err
	}
	if cfg.BreakerCooldown, err = durationEnv(getenv, "NEXTMOCA_BREAKER_COOLDOWN", DefaultBreakerCooldown); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate reports the first invalid setting, after defaults are applied.
func (c *Config) Validate() error {
	cfg := c.withDefaults()
	if cfg.APIKey == "" {
		return errors.New("NEXTMOCA_API_KEY is required")
	}
	for _, choice := range []struct {
		key, value string
		allowed    []string
	}{
		{"NEXTMOCA_MODE", cfg.Mode, modes},
		{"NEXTMOCA_REQUEST_ADAPTER", cfg.RequestAdapter, adapters},
		{"NEXTMOCA_UNSUPPORTED_SHAPE", cfg.UnsupportedShape, failureActions},
		{"NEXTMOCA_ON_SELECTION_ERROR", cfg.OnSelectionError, failureActions},
	} {
		if !slices.Contains(choice.allowed, choice.value) {
			return fmt.Errorf("%s %q is invalid", choice.key, choice.value)
		}
	}
	for _, positive := range []struct {
		key   string
		value int64
	}{
		{"NEXTMOCA_MAX_CONTEXT_TOKENS", int64(cfg.MaxContextTokens)},
		{"NEXTMOCA_CAPACITY_TOKENS", int64(cfg.CapacityTokens)},
		{"NEXTMOCA_BREAKER_FAILURES", int64(cfg.BreakerFailures)},
		{"NEXTMOCA_TIMEOUT", int64(cfg.Timeout)},
		{"NEXTMOCA_BREAKER_COOLDOWN", int64(cfg.BreakerCooldown)},
	} {
		if positive.value <= 0 {
			return fmt.Errorf("%s must be positive", positive.key)
		}
	}
	return nil
}

// Run serves the ExternalProcessor on cfg.ListenAddress, and /healthz and
// /metrics on cfg.HealthAddress when it is set, until ctx is done or either
// server fails. It returns an error when the configuration is invalid, when
// an address cannot be bound, or when a server fails while serving. After a
// shutdown requested through ctx it returns nil; open streams get a grace
// period of a few seconds before they are closed.
func Run(ctx context.Context, cfg Config) error {
	cfg = cfg.withDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	listenConfig := &net.ListenConfig{}
	grpcListener, err := listenConfig.Listen(ctx, "tcp", cfg.ListenAddress)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddress, err)
	}
	var healthListener net.Listener
	if cfg.HealthAddress != "" {
		if healthListener, err = listenConfig.Listen(ctx, "tcp", cfg.HealthAddress); err != nil {
			_ = grpcListener.Close()
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("listen on %s: %w", cfg.HealthAddress, err)
		}
	}
	return serve(ctx, &cfg, grpcListener, healthListener)
}

// serve runs the servers on the given listeners. A nil healthListener runs
// without the health server.
func serve(ctx context.Context, cfg *Config, grpcListener, healthListener net.Listener) error {
	telemetry := metrics.New()
	grpcServer := newGRPCServer(cfg, telemetry)
	failed := make(chan error, 2)

	var health *http.Server
	if healthListener != nil {
		health = &http.Server{Handler: managementHandler(telemetry), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := health.Serve(healthListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("health endpoint: %w", err)
			}
		}()
	}
	go func() {
		slog.Info("Next Moca Envoy ExtProc listening", "address", grpcListener.Addr().String(), "mode", cfg.Mode, "adapter", cfg.RequestAdapter)
		if err := grpcServer.Serve(grpcListener); err != nil {
			failed <- fmt.Errorf("gRPC server: %w", err)
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-failed:
	}
	stopGRPC(grpcServer)
	if health != nil {
		shutdownContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := health.Shutdown(shutdownContext); err != nil {
			slog.Warn("health endpoint shutdown", "error", err)
			_ = health.Close()
		}
	}
	return runErr
}

// stopGRPC lets open streams finish for up to shutdownTimeout, then closes
// their connections without waiting further for their handlers.
func stopGRPC(grpcServer *grpc.Server) {
	stopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(shutdownTimeout):
		grpcServer.Stop()
	}
}

func newGRPCServer(cfg *Config, telemetry *metrics.Metrics) *grpc.Server {
	grpcServer := grpc.NewServer()
	runtime := extproc.Config{
		Mode: cfg.Mode, RequestAdapter: cfg.RequestAdapter, UnsupportedShape: cfg.UnsupportedShape,
		OnSelectionError: cfg.OnSelectionError, MaxContextTokens: cfg.MaxContextTokens,
		CapacityTokens: cfg.CapacityTokens, OperatingPoint: cfg.OperatingPoint,
	}
	hosted := nextmoca.Config{
		Endpoint: cfg.Endpoint, APIKey: cfg.APIKey, Mode: cfg.Mode, OperatingPoint: cfg.OperatingPoint,
		MaxContextTokens: cfg.MaxContextTokens, CapacityTokens: cfg.CapacityTokens, Autochunk: true,
		Timeout: cfg.Timeout, BreakerFailures: cfg.BreakerFailures, BreakerCooldown: cfg.BreakerCooldown,
	}
	extprocv3.RegisterExternalProcessorServer(grpcServer, extproc.NewServer(&runtime, nextmoca.NewHTTPClient(&hosted), telemetry))
	return grpcServer
}

func managementHandler(telemetry *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", telemetry.Handler())
	mux.HandleFunc("/healthz", func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/healthz" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

// withDefaults fills unset fields. HealthAddress stays empty when unset, so
// an embedding program can run without a health server.
func (c *Config) withDefaults() Config {
	cfg := *c
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	setDefault(&cfg.ListenAddress, DefaultListenAddress)
	setDefault(&cfg.Endpoint, DefaultEndpoint)
	setDefault(&cfg.Mode, DefaultMode)
	setDefault(&cfg.RequestAdapter, DefaultRequestAdapter)
	setDefault(&cfg.UnsupportedShape, DefaultUnsupportedShape)
	setDefault(&cfg.OnSelectionError, DefaultOnSelectionError)
	setDefault(&cfg.OperatingPoint, DefaultOperatingPoint)
	setDefault(&cfg.MaxContextTokens, DefaultMaxContextTokens)
	setDefault(&cfg.CapacityTokens, DefaultCapacityTokens)
	setDefault(&cfg.BreakerFailures, DefaultBreakerFailures)
	setDefault(&cfg.Timeout, DefaultTimeout)
	setDefault(&cfg.BreakerCooldown, DefaultBreakerCooldown)
	return cfg
}

func setDefault[T comparable](field *T, fallback T) {
	var zero T
	if *field == zero {
		*field = fallback
	}
}

func env(getenv func(string) string, key, fallback string) string {
	if value := strings.TrimSpace(getenv(key)); value != "" {
		return value
	}
	return fallback
}

func intEnv(getenv func(string) string, key string, fallback int) (int, error) {
	value := strings.TrimSpace(getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return parsed, nil
}

func durationEnv(getenv func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return parsed, nil
}
