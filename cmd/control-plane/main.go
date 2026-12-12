package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/operator"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "control-plane:", err)
		os.Exit(1)
	}
}

func run(arguments []string) error {
	flags := flag.NewFlagSet("control-plane", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	listen := flags.String("listen", "127.0.0.1:8443", "loopback IP and port for the Worker HTTPS API")
	operatorListen := flags.String("operator-listen", "", "optional loopback IP and port for the private Operator API")
	runBudget := flags.Duration("run-execution-budget", 10*time.Minute, "cumulative Execution wall time for a new Agent Run")
	certFile := flags.String("tls-cert", "", "PEM server certificate")
	keyFile := flags.String("tls-key", "", "PEM server private key")
	leaseDuration := flags.Duration("lease-duration", 2*time.Minute, "duration granted to one Execution")
	recoveryWindow := flags.Duration("recovery-window", 30*time.Second, "bounded same-Worker recovery window after a missed lease heartbeat")
	if err := flags.Parse(arguments); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stdout, "Usage: control-plane --tls-cert CERT --tls-key KEY [options]")
			flags.SetOutput(os.Stdout)
			flags.PrintDefaults()
			fmt.Fprintln(os.Stdout, "Set AGENT_DATABASE_URL. The Operator listener also needs AGENT_MODEL_BASE_URL, AGENT_MODEL_NAME and, for remote providers, AGENT_MODEL_CREDENTIAL.")
			return nil
		}
		return errors.New("invalid Control Plane options (use --help)")
	}
	if flags.NArg() != 0 {
		return errors.New("Control Plane accepts no positional arguments")
	}
	if !loopback(*listen) {
		return errors.New("--listen must use a loopback IP and valid port")
	}
	if *operatorListen != "" && !loopback(*operatorListen) {
		return errors.New("--operator-listen must use a loopback IP and valid port")
	}
	if *runBudget <= 0 {
		return errors.New("--run-execution-budget must be positive")
	}
	if *certFile == "" || *keyFile == "" {
		return errors.New("--tls-cert and --tls-key are required")
	}
	if os.Getenv("AGENT_DATABASE_URL") == "" {
		return errors.New("AGENT_DATABASE_URL is required")
	}
	if *leaseDuration < 100*time.Millisecond || *leaseDuration > time.Hour {
		return errors.New("--lease-duration must be between 100ms and 1h")
	}
	certificate, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		return errors.New("cannot load Control Plane TLS certificate and private key")
	}
	store, err := executionqueue.NewStoreWithRecovery(os.Getenv("AGENT_DATABASE_URL"), *leaseDuration, *recoveryWindow)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	startupCtx, cancelStartup := context.WithTimeout(ctx, 10*time.Second)
	err = store.CheckReady(startupCtx)
	cancelStartup()
	if err != nil {
		return err
	}
	sweepCtx, cancelSweep := context.WithCancel(ctx)
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		sweepRecovery(sweepCtx, store, min(time.Second, *leaseDuration/4))
	}()
	defer func() { cancelSweep(); <-sweepDone }()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return errors.New("cannot bind loopback Worker API listener")
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           workerapi.NewHandler(store),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       35 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	completed := make(chan error, 2)
	defer server.Close()
	var private *http.Server
	var local net.Listener
	if *operatorListen != "" {
		provider, err := model.New(os.Getenv("AGENT_MODEL_BASE_URL"), os.Getenv("AGENT_MODEL_NAME"), os.Getenv("AGENT_MODEL_CREDENTIAL"))
		if err != nil {
			return err
		}
		db, err := pgxpool.New(ctx, os.Getenv("AGENT_DATABASE_URL"))
		if err != nil {
			return errors.New("invalid Operator database configuration")
		}
		defer db.Close()
		local, err = net.Listen("tcp", *operatorListen)
		if err != nil {
			return errors.New("cannot bind loopback Operator API listener")
		}
		defer local.Close()
		app := operator.New(db, provider, *runBudget)
		loopCtx, stopLoop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); app.Run(loopCtx) }()
		defer func() { stopLoop(); <-done }()
		private = &http.Server{Handler: app.Handler(), BaseContext: func(net.Listener) context.Context { return loopCtx }, ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
		defer private.Close()
	}
	go func() { completed <- server.ServeTLS(listener, "", "") }()
	fmt.Fprintf(os.Stdout, "Worker API listening on https://%s\n", listener.Addr())
	if private != nil {
		go func() { completed <- private.Serve(local) }()
		fmt.Fprintf(os.Stdout, "Operator API listening on http://%s\n", local.Addr())
	}
	select {
	case err := <-completed:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return errors.New("Control Plane listener failed")
	case <-ctx.Done():
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		if private != nil {
			_ = private.Shutdown(shutdownCtx)
		}
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return errors.New("Worker API graceful shutdown deadline exceeded")
		}
		return nil
	}
}

func loopback(address string) bool {
	host, port, err := net.SplitHostPort(address)
	number, portErr := strconv.Atoi(port)
	return err == nil && net.ParseIP(host).IsLoopback() && portErr == nil && number >= 0 && number <= 65535
}

// Recovery must converge even when no Worker or Operator is polling a record.
// A database outage keeps the original deadlines and retries without log spam.
func sweepRecovery(ctx context.Context, store *executionqueue.Store, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	reportedFailure := false
	for {
		err := store.SweepRecovery(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !reportedFailure {
			fmt.Fprintln(os.Stderr, "Control Plane recovery sweep failed; retrying with the original deadlines")
		}
		reportedFailure = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
