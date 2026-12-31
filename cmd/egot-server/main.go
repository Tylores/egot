package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Tylores/egot/internal/egotserver"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/webui"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() (result error) {
	cfg := egotserver.DefaultConfig()
	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTPS mTLS IEEE 2030.5 listen address (host:port)")
	flag.StringVar(&cfg.UIAddr, "ui-addr", cfg.UIAddr, "Localhost HTTP listen address for Workbench Web UI (empty disables UI)")
	operatorAddr := flag.String("operator-addr", cfg.UIAddr, "Loopback HTTP operator address when -ui-addr is empty (empty disables both)")
	flag.StringVar(&cfg.DBPath, "db", cfg.DBPath, "Path to unified SQLite database")
	flag.StringVar(&cfg.SSLDir, "ssl", cfg.SSLDir, "Directory containing ca.crt and client certs")
	flag.StringVar(&cfg.CertFile, "cert", "", "Path to server TLS certificate (defaults to <ssl>/server.crt)")
	flag.StringVar(&cfg.KeyFile, "key", "", "Path to server TLS private key (defaults to <ssl>/server.key)")
	flag.Parse()

	uiEnabled := strings.TrimSpace(cfg.UIAddr) != ""
	adminAddr := strings.TrimSpace(cfg.UIAddr)
	if !uiEnabled {
		adminAddr = strings.TrimSpace(*operatorAddr)
	}
	if adminAddr != "" {
		host, port, err := net.SplitHostPort(adminAddr)
		if err != nil {
			return fmt.Errorf("admin address: %w", err)
		}
		if host == "localhost" {
			host = "127.0.0.1"
		}
		if !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("admin address must be loopback: %s", adminAddr)
		}
		adminAddr = net.JoinHostPort(host, port)
	}

	if cfg.CertFile == "" {
		cfg.CertFile = filepath.Join(cfg.SSLDir, "server.crt")
	}
	if cfg.KeyFile == "" {
		cfg.KeyFile = filepath.Join(cfg.SSLDir, "server.key")
	}

	// Open a single unified SQLite database shared across all handlers, operator, and device registry.
	repo := store.New(cfg.DBPath)
	if err := repo.Load(); err != nil {
		return fmt.Errorf("load store (%s): %w", cfg.DBPath, err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		flushErr := repo.FlushMUPReadings(ctx)
		result = errors.Join(result, flushErr, repo.Close())
	}()

	reg := registry.NewWithDB(repo.DB(), repo.ReadDB())
	if err := reg.Load(); err != nil {
		return fmt.Errorf("load registry: %w", err)
	}
	defer reg.Close()

	// Auto-populate authorized client certificates from SSL directory.
	if err := reg.PopulateFromCertDir(cfg.SSLDir); err != nil {
		log.Printf("warning: populate certs from %s: %v", cfg.SSLDir, err)
	}

	mux, opSvc, err := egotserver.NewMux(repo, reg)
	if err != nil {
		return err
	}
	if err := opSvc.SeedDefaultTariff(); err != nil {
		return fmt.Errorf("seed default tariff: %w", err)
	}

	handler := mux
	var wb *webui.Workbench
	var uiSrv *http.Server

	if uiEnabled {
		wb, err = webui.New(webui.Options{
			SSLDir:   cfg.SSLDir,
			MTLSAddr: cfg.Addr,
			UIAddr:   adminAddr,
			Operator: opSvc,
			Registry: reg,
		})
		if err != nil {
			return fmt.Errorf("init workbench webui: %w", err)
		}
		handler = wb.Traffic.Middleware(mux)
		uiSrv = wb.NewHTTPServer()
		uiSrv.Handler = egotserver.NewAdminHandler(opSvc, wb.Handler(), wb.Traffic.Middleware)
	} else if adminAddr != "" {
		uiSrv = &http.Server{
			Addr:              adminAddr,
			Handler:           egotserver.NewAdminHandler(opSvc, nil, nil),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
	}

	srv, err := egotserver.NewHTTPServer(cfg.Addr, cfg.SSLDir, handler)
	if err != nil {
		return fmt.Errorf("init mTLS server: %w", err)
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil && rl.Cur < 65536 {
		log.Printf("Note: open-file soft limit is %d; when running >1,000 concurrent mTLS DER clients, set `ulimit -n 65536` and widen `net.ipv4.ip_local_port_range`.", rl.Cur)
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("Starting egot-server (mTLS) on https://%s (db=%s)", cfg.Addr, cfg.DBPath)
		if err := srv.ListenAndServeTLS(cfg.CertFile, cfg.KeyFile); !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("mTLS listener: %w", err)
		}
	}()
	if uiSrv != nil {
		go func() {
			log.Printf("Starting operator API on http://%s (UI enabled: %t)", adminAddr, uiEnabled)
			if err := uiSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("admin listener: %w", err)
			}
		}()
	}

	select {
	case <-sigChan:
	case result = <-errCh:
	}
	log.Println("Shutting down egot-server...")
	stopped := make(chan error, 2)
	go func() { stopped <- shutdown(srv) }()
	if uiSrv != nil {
		go func() { stopped <- shutdown(uiSrv) }()
		result = errors.Join(result, <-stopped)
	}
	result = errors.Join(result, <-stopped)
	if wb != nil {
		wb.Runs.StopRun()
	}
	return result
}

func shutdown(srv *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), max(35*time.Second, srv.WriteTimeout))
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(fmt.Errorf("shutdown %s: %w", srv.Addr, err), srv.Close())
	}
	return nil
}
