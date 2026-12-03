package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"apihub/internal/server"
	"apihub/internal/store"
)

func main() {
	var (
		addr    = flag.String("addr", env("ADDR", ":8080"), "listen address")
		dataDir = flag.String("data", env("DATA_DIR", "./data"), "data directory")
	)
	flag.Parse()

	logger := log.New(os.Stdout, "[apihub] ", log.LstdFlags|log.Lmsgprefix)
	dbPath := filepath.Join(*dataDir, "apihub.db")
	db, err := store.Open(dbPath)
	if err != nil {
		logger.Fatalf("open database: %v", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		logger.Fatalf("migrate: %v", err)
	}
	if db.GetSetting("session_secret", "") == "" {
		_ = db.SetSetting("session_secret", randHex(32))
	}

	srv, err := server.New(db, logger)
	if err != nil {
		logger.Fatalf("init server: %v", err)
	}

	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go maintenance(ctx, db, logger)

	go func() {
		logger.Printf("apihub %s listening on %s (data: %s)", server.Version, *addr, *dataDir)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	logger.Printf("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutCtx)
}

func maintenance(ctx context.Context, db *store.DB, logger *log.Logger) {
	recover := time.NewTicker(30 * time.Second)
	purge := time.NewTicker(time.Hour)
	defer recover.Stop()
	defer purge.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-recover.C:
			if n, err := db.RecoverExpired(); err == nil && n > 0 {
				logger.Printf("auto-recovered %d channel(s) after cooldown", n)
			}
		case <-purge.C:
			days := db.GetSettingInt("log_retention_days", 30)
			before := time.Now().AddDate(0, 0, -days).Unix()
			if n, err := db.PurgeLogs(before); err == nil && n > 0 {
				logger.Printf("purged %d log rows older than %d days", n, days)
			}
		}
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
