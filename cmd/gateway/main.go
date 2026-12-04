// Command gateway runs GatewayKit.
//
//	gateway path/to/gateway.yaml
//	GATEWAY_CONFIG=path/to/gateway.yaml gateway
//
// With -admin, a live view of the running gateway (routes, circuit breaker
// state, counters, recent requests) is served on that address:
//
//	gateway -admin 127.0.0.1:8081 gateway.yaml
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

	"github.com/scottopolis/gatewaykit/internal/admin"
	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/gateway"
	"github.com/scottopolis/gatewaykit/internal/metrics"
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
	adminAddr := flag.String("admin", "", `serve the live admin page on this address, e.g. "127.0.0.1:8081" (off by default)`)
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
	// Collect live state only when someone is there to look at it.
	var live *metrics.Metrics
	if *adminAddr != "" {
		live = metrics.New(nil)
	}
	g, err := gateway.New(cfg, gateway.Options{Logger: log, Metrics: live})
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
	errc := make(chan error, 2)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("gateway listening", "port", cfg.Gateway.Port, "routes", len(cfg.Routes), "config", path)

	// The admin page is a second server on its own address, so it can never
	// collide with a route in the config and can be bound to an interface the
	// public cannot reach. Its failure to start is fatal: the operator asked
	// for it, and silently serving without it would mislead them.
	var adminSrv *http.Server
	if live != nil {
		adminSrv = &http.Server{
			Addr: *adminAddr,
			Handler: admin.Handler(admin.Options{
				Metrics:    live,
				ConfigPath: path,
				GatewayURL: fmt.Sprintf("http://127.0.0.1:%d", cfg.Gateway.Port),
			}),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() { errc <- adminSrv.ListenAndServe() }()
		log.Info("admin page listening", "addr", *adminAddr)
	}

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if adminSrv != nil {
		_ = adminSrv.Shutdown(shutdownCtx)
	}
	return srv.Shutdown(shutdownCtx)
}
