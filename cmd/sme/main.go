package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"story-memory-engine/internal/sme"
)

func main() {
	loadEnvFile(".env")
	logPath := env("SME_LOG_FILE", filepath.Join("logs", "sme.log"))
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		log.Fatalf("create log directory: %v", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		log.Fatalf("open log file: %v", err)
	}
	defer logFile.Close()
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds | log.LUTC)
	log.SetOutput(io.MultiWriter(os.Stdout, logFile))
	log.Printf("event=logger_ready file=%q", logPath)

	dsn := env("SME_DATABASE_URL", "postgres://sme:sme-local-dev@localhost:5432/sme?sslmode=disable")
	addr := env("SME_LISTEN_ADDR", ":8080")
	db, err := sme.OpenDB(context.Background(), dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := sme.Migrate(context.Background(), db, "migrations"); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: addr, Handler: sme.NewServer(db, os.Getenv("SME_API_TOKEN")).Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("Story Memory Engine listening on %s", addr)
	log.Fatal(srv.ListenAndServe())
}

func loadEnvFile(path string) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(contents), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
