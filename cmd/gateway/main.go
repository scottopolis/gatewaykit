// Command gateway runs GatewayKit.
//
//	gateway path/to/gateway.yaml
//	GATEWAY_CONFIG=path/to/gateway.yaml gateway
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/gateway"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	// Accept the config path as -config, a positional argument, or
	// GATEWAY_CONFIG, in that order of precedence.
	flagPath := flag.String("config", "", "path to the gateway YAML config")
	flag.Parse()
	path := *flagPath
	if path == "" {
		path = flag.Arg(0)
	}
	if path == "" {
		path = os.Getenv("GATEWAY_CONFIG")
	}
	if path == "" {
		return errors.New("usage: gateway -config <config.yaml> (or a positional path, or GATEWAY_CONFIG)")
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	g, err := gateway.New(cfg, gateway.Options{Logger: log})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.Gateway.Port),
		Handler: g,
		// Bound how long a client may take to send headers, so slow clients
		// cannot hold connections open forever (slowloris).
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	// On SIGINT/SIGTERM, stop accepting connections and let in-flight
	// requests finish, up to a limit.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("gateway listening", "port", cfg.Gateway.Port, "routes", len(cfg.Routes), "config", path)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
