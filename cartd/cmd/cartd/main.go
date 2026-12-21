package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/engine"
	"github.com/faultysegment/cart/cartd/internal/ptymgr"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/store"
)

func main() {
	var (
		cfgPath      = flag.String("config", envOr("CART_CONFIG", config.DefaultPath()), "path to config.json")
		sockPath     = flag.String("socket", os.Getenv("CART_SOCKET"), "Unix domain socket path (overrides config)")
		stateDir     = flag.String("state-dir", os.Getenv("CART_STATE_DIR"), "state directory for JetStream, blobs, and bare repos")
		remoteListen = flag.String("remote-listen", os.Getenv("CART_REMOTE_LISTEN"), "opt-in remote TCP listen address (requires TLS + bearer token)")
		tlsCert      = flag.String("tls-cert", os.Getenv("CART_TLS_CERT"), "TLS certificate file for remote listener")
		tlsKey       = flag.String("tls-key", os.Getenv("CART_TLS_KEY"), "TLS private key file for remote listener")
		bearerToken  = flag.String("bearer-token", os.Getenv("CART_BEARER_TOKEN"), "static bearer token for remote TLS listener")
	)
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if *stateDir != "" {
		cfg.StateDir = *stateDir
	}
	if *sockPath != "" {
		cfg.SocketPath = *sockPath
	}
	if *remoteListen != "" {
		cfg.Remote.ListenAddr = *remoteListen
	}
	if *tlsCert != "" {
		cfg.Remote.TLSCertFile = *tlsCert
	}
	if *tlsKey != "" {
		cfg.Remote.TLSKeyFile = *tlsKey
	}
	if *bearerToken != "" {
		cfg.Remote.BearerToken = *bearerToken
	}

	st, err := store.Open(cfg.StateDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reg := runner.DefaultRegistry()
	ociClient := runner.NewCLIOciClient()
	containerRunner := runner.NewContainerRunner(ociClient)
	orch := engine.NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), reg)
	orch.SetContainerBackend(ociClient, containerRunner)
	if err := orch.RecoverRuns(ctx); err != nil {
		log.Printf("recover runs warning: %v", err)
	}
	if err := orch.StartWorkers(ctx); err != nil {
		log.Fatalf("start workers: %v", err)
	}
	defer orch.Stop()

	ptyMgr := ptymgr.NewManager(ptymgr.DefaultReplayBytes)
	defer ptyMgr.CloseAll()

	srv := rpc.NewServer(rpc.Deps{
		Config:       cfg,
		ConfigPath:   *cfgPath,
		Store:        st,
		Orchestrator: orch,
		Registry:     reg,
		PTYManager:   ptyMgr,
		OCIClient:    ociClient,
	})

	errCh := make(chan error, 2)
	go func() {
		log.Printf("cartd listening on unix://%s", cfg.SocketPath)
		errCh <- srv.ServeUnix(ctx, cfg.SocketPath)
	}()

	if cfg.Remote.ListenAddr != "" {
		go func() {
			log.Printf("cartd listening on tls://%s", cfg.Remote.ListenAddr)
			errCh <- srv.ServeTLS(ctx, cfg.Remote.ListenAddr, cfg.Remote.TLSCertFile, cfg.Remote.TLSKeyFile, cfg.Remote.BearerToken)
		}()
	}

	select {
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "cartd shutting down...")
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Fatalf("cartd serve error: %v", err)
		}
	}
}

func envOr(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}
