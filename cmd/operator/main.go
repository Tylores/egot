package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/routes"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/internal/tlsutil"
)

func main() {
	addr := flag.String("addr", routes.Operator, "HTTPS listen address")
	dbPath := flag.String("db", filepath.Join("data", "egot.db"), "Path to unified SQLite database")
	sslDir := flag.String("ssl", "./ssl", "Directory containing TLS certificates")
	flag.Parse()

	repo := store.New(*dbPath)
	if err := repo.Load(); err != nil {
		log.Fatalf("load store: %v", err)
	}
	defer repo.Close()

	reg := registry.NewWithDB(repo.DB())
	if err := reg.Load(); err != nil {
		log.Fatalf("load registry: %v", err)
	}
	defer reg.Close()
	_ = reg.PopulateFromCertDir(*sslDir)

	svc := operator.NewService(repo, reg)
	if err := svc.SeedDefaultTariff(); err != nil {
		log.Fatalf("seed default tariff: %v", err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)

	cfg, err := tlsutil.NewServerConfig(*sslDir)
	if err != nil {
		log.Fatal(err)
	}
	server := http.Server{
		Addr:              *addr,
		TLSConfig:         cfg,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("Starting operator on https://%s (db=%s)", *addr, *dbPath)
		if err := server.ListenAndServeTLS(filepath.Join(*sslDir, "server.crt"), filepath.Join(*sslDir, "server.key")); err != nil && err != http.ErrServerClosed {
			log.Fatalf("operator failed: %v", err)
		}
	}()

	<-sigChan
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}
