// Command llmgate is a small authenticated gateway in front of a local Ollama server.
// It checks a per-client API key, enforces a per-key rate limit and a model allowlist,
// forwards allowed requests to Ollama, streams the reply back, and logs every call
// without logging prompts or keys.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8120", "address to listen on")
	upstream := flag.String("upstream", "http://127.0.0.1:11434", "Ollama base URL")
	keysPath := flag.String("keys", "keys.json", "path to the hashed API keys file")
	models := flag.String("models", "", "comma-separated model allowlist (empty allows all)")
	rate := flag.Float64("rate", 1, "requests per second allowed per key")
	burst := flag.Int("burst", 5, "requests a key may make at once before the rate applies")
	maxBody := flag.Int64("max-body", 1<<20, "largest request body accepted, in bytes")
	timeout := flag.Duration("timeout", 2*time.Minute, "longest an upstream call may run")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	keys, err := LoadKeys(*keysPath)
	if err != nil {
		log.Error("loading keys", "err", err)
		os.Exit(1)
	}
	up, err := url.Parse(*upstream)
	if err != nil || up.Scheme == "" || up.Host == "" {
		log.Error("invalid upstream URL", "upstream", *upstream)
		os.Exit(1)
	}

	cfg := Config{
		Upstream:        up,
		Models:          parseModels(*models),
		MaxBody:         *maxBody,
		UpstreamTimeout: *timeout,
	}
	handler := NewGateway(cfg, keys, NewLimiter(*rate, *burst), log)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: streamed replies can run long. Each upstream call
		// is bounded by -timeout instead.
	}

	go func() {
		log.Info("listening", "addr", *listen, "upstream", up.String(), "keys", keys.Len())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server stopped", "err", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("shutdown", "err", err)
	}
}

func parseModels(s string) map[string]bool {
	m := map[string]bool{}
	for _, name := range strings.Split(s, ",") {
		if name = strings.TrimSpace(name); name != "" {
			m[name] = true
		}
	}
	return m
}
