package main

import (
	"context"
	"flag"
	"log"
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
	cfg := egotserver.DefaultConfig()
	flag.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTPS mTLS IEEE 2030.5 listen address (host:port)")
	flag.StringVar(&cfg.UIAddr, "ui-addr", cfg.UIAddr, "Localhost HTTP listen address for Workbench Web UI (empty disables UI)")
	flag.StringVar(&cfg.DBPath, "db", cfg.DBPath, "Path to unified SQLite database")
	flag.StringVar(&cfg.SSLDir, "ssl", cfg.SSLDir, "Directory containing ca.crt and client certs")
	flag.StringVar(&cfg.CertFile, "cert", "", "Path to server TLS certificate (defaults to <ssl>/server.crt)")
	flag.StringVar(&cfg.KeyFile, "key", "", "Path to server TLS private key (defaults to <ssl>/server.key)")
	flag.Parse()

	if cfg.CertFile == "" {
		cfg.CertFile = filepath.Join(cfg.SSLDir, "server.crt")
	}
	if cfg.KeyFile == "" {
		cfg.KeyFile = filepath.Join(cfg.SSLDir, "server.key")
	}

	// Open a single unified SQLite database shared across all handlers, operator, and device registry.
	repo := store.New(cfg.DBPath)
	if err := repo.Load(); err != nil {
		log.Fatalf("load store (%s): %v", cfg.DBPath, err)
	}
	defer func() {
		if err := repo.Close(); err != nil {
			log.Printf("close store: %v", err)
		}
	}()

	reg := registry.NewWithDB(repo.DB(), repo.ReadDB())
	if err := reg.Load(); err != nil {
		log.Fatalf("load registry: %v", err)
	}
	defer reg.Close()

	// Auto-populate authorized client certificates from SSL directory.
	if err := reg.PopulateFromCertDir(cfg.SSLDir); err != nil {
		log.Printf("warning: populate certs from %s: %v", cfg.SSLDir, err)
	}

	mux, opSvc := egotserver.NewMux(repo, reg)
	if err := opSvc.SeedDefaultTariff(); err != nil {
		log.Fatalf("seed default tariff: %v", err)
	}

	var handler http.Handler = mux
	var wb *webui.Workbench
	var uiSrv *http.Server

	if uiAddr := strings.TrimSpace(cfg.UIAddr); uiAddr != "" {
		var err error
		wb, err = webui.New(webui.Options{
			SSLDir:   cfg.SSLDir,
			MTLSAddr: cfg.Addr,
			UIAddr:   uiAddr,
			Operator: opSvc,
			Registry: reg,
		})
		if err != nil {
			log.Fatalf("init workbench webui: %v", err)
		}
		handler = wb.Traffic.Middleware(mux)
		uiSrv = wb.NewHTTPServer()
	}

	srv, err := egotserver.NewHTTPServer(cfg.Addr, cfg.SSLDir, handler)
	if err != nil {
		log.Fatalf("init mTLS server: %v", err)
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil && rl.Cur < 65536 {
		log.Printf("Note: open-file soft limit is %d; when running >1,000 concurrent mTLS DER clients, set `ulimit -n 65536` and widen `net.ipv4.ip_local_port_range`.", rl.Cur)
	}

	go func() {
		log.Printf("Starting unified egot-server (mTLS) on https://%s (db=%s)", cfg.Addr, cfg.DBPath)
		if err := srv.ListenAndServeTLS(cfg.CertFile, cfg.KeyFile); err != nil && err != http.ErrServerClosed {
			log.Fatalf("egot-server mTLS listener failed: %v", err)
		}
	}()

	if uiSrv != nil {
		go func() {
			log.Printf("Starting EGoT Workbench Web UI (HTTP) on http://%s/ui/", cfg.UIAddr)
			if err := uiSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("egot-server UI listener failed: %v", err)
			}
		}()
	}

	<-sigChan
	log.Println("Shutting down egot-server...")
	if wb != nil {
		wb.Runs.StopRun()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if uiSrv != nil {
		if err := uiSrv.Shutdown(ctx); err != nil {
			log.Printf("UI server shutdown error: %v", err)
		}
	}
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("mTLS server shutdown error: %v", err)
	}
	log.Println("egot-server stopped cleanly.")
}
