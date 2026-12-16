package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gdrive/internal/auth"
	"gdrive/internal/db"
	"gdrive/internal/handler"
	"gdrive/internal/storage"
	"gdrive/internal/web"
)

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		if port := os.Getenv("PORT"); port != "" {
			addr = ":" + port
		} else {
			addr = ":8080"
		}
	}
	isRender := os.Getenv("RENDER") != ""

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		if isRender {
			log.Fatal("DATABASE_URL must be set when running on Render")
		}
		dsn = "postgres://postgres:postgres@localhost:5432/gdrive?sslmode=disable"
	}
	storageDir := envOr("STORAGE_DIR", "./data/blobs")
	secureCookie := os.Getenv("SECURE_COOKIE") == "true"

	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		if isRender {
			log.Fatal("JWT_SECRET must be set when running on Render")
		}
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			log.Fatalf("generate ephemeral jwt secret: %v", err)
		}
		jwtSecret = hex.EncodeToString(buf[:])
		log.Println("warn: JWT_SECRET not set; using ephemeral random secret (sessions reset on restart)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := db.NewStore(ctx, dsn)
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}
	defer store.Close()

	if err := store.Migrate(ctx); err != nil {
		log.Fatalf("migrate database: %v", err)
	}

	blobStore, err := storage.NewLocalStorage(storageDir)
	if err != nil {
		log.Fatalf("init local storage: %v", err)
	}
	defer blobStore.Close()

	views, err := web.NewRenderer()
	if err != nil {
		log.Fatalf("init templates: %v", err)
	}

	authMgr := auth.NewManager(jwtSecret, 24*time.Hour, secureCookie)
	router := handler.NewServer(store, blobStore, authMgr, views)

	srv := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("GoDrive listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
