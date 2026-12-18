package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Config holds the gateway's settings.
type Config struct {
	Upstream        *url.URL        // Ollama base URL
	Models          map[string]bool // allowed models; empty allows all
	MaxBody         int64           // largest request body accepted, in bytes
	UpstreamTimeout time.Duration   // longest an upstream call may run
}

// Only these Ollama endpoints are exposed. Everything else (pulling or
// deleting models, for example) stays private to the host.
var allowedPaths = map[string]bool{
	"/api/chat":     true,
	"/api/generate": true,
}

type gateway struct {
	cfg     Config
	keys    *KeyStore
	limiter *Limiter
	log     *slog.Logger
	client  *http.Client
}

// NewGateway returns the HTTP handler for the gateway.
func NewGateway(cfg Config, keys *KeyStore, limiter *Limiter, log *slog.Logger) http.Handler {
	g := &gateway{cfg: cfg, keys: keys, limiter: limiter, log: log, client: &http.Client{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", g.health)
	mux.HandleFunc("/", g.proxy)
	return mux
}

func (g *gateway) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, "ok\n")
}

func (g *gateway) proxy(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	var keyName, model string

	// One log line per request. Prompts, replies and keys are never logged.
	defer func() {
		g.log.Info("request",
			"key", keyName,
			"method", r.Method,
			"path", r.URL.Path,
			"model", model,
			"status", rec.status,
			"bytes_out", rec.bytes,
			"ms", time.Since(start).Milliseconds(),
		)
	}()

	if r.Method != http.MethodPost || !allowedPaths[r.URL.Path] {
		writeError(rec, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}

	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeError(rec, http.StatusUnauthorized, "unauthorized", "missing bearer token")
		return
	}
	if keyName = g.keys.Lookup(token); keyName == "" {
		writeError(rec, http.StatusUnauthorized, "unauthorized", "invalid API key")
		return
	}

	if !g.limiter.Allow(keyName) {
		rec.Header().Set("Retry-After", "1")
		writeError(rec, http.StatusTooManyRequests, "rate_limited", "too many requests for this key")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, g.cfg.MaxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(rec, http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
		} else {
			writeError(rec, http.StatusBadRequest, "bad_request", "could not read request body")
		}
		return
	}

	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		writeError(rec, http.StatusBadRequest, "bad_request", "body must be JSON with a model field")
		return
	}
	model = req.Model
	if len(g.cfg.Models) > 0 && !g.cfg.Models[model] {
		writeError(rec, http.StatusForbidden, "model_not_allowed", "this model is not available through the gateway")
		return
	}

	// The upstream call ends when it times out or when the client goes away.
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.UpstreamTimeout)
	defer cancel()

	// A fresh request is built, so the client's Authorization header and any
	// other client headers never reach Ollama.
	target := g.cfg.Upstream.JoinPath(r.URL.Path)
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		writeError(rec, http.StatusInternalServerError, "internal", "could not build upstream request")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")

	resp, err := g.client.Do(upReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			writeError(rec, http.StatusGatewayTimeout, "upstream_timeout", "the model took too long to respond")
		} else {
			writeError(rec, http.StatusBadGateway, "upstream_unavailable", "the model server is not reachable")
		}
		g.log.Warn("upstream error", "key", keyName, "err", err)
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		rec.Header().Set("Content-Type", ct)
	}
	rec.WriteHeader(resp.StatusCode)
	streamCopy(rec, resp.Body)
}

// streamCopy copies the upstream reply to the client, flushing after each
// chunk so streamed tokens arrive as they are generated.
func streamCopy(w http.ResponseWriter, r io.Reader) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // client went away
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func bearerToken(header string) (string, bool) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	token = strings.TrimSpace(token)
	return token, ok && token != ""
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

// statusRecorder remembers the status and byte count for the log line.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.wroteHeader {
		return
	}
	s.status = code
	s.wroteHeader = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
