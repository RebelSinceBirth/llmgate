package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const testKey = "test-key-123"

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// fakeOllama answers like Ollama and records the last Authorization header it saw.
type fakeOllama struct {
	srv      *httptest.Server
	lastAuth string
	calls    int
}

func newFakeOllama(t *testing.T) *fakeOllama {
	f := &fakeOllama{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		f.lastAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/x-ndjson")
		io.WriteString(w, `{"message":{"content":"hi"},"done":true}`+"\n")
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func newTestGateway(t *testing.T, upstream string, burst int, models ...string) http.Handler {
	t.Helper()
	keys, err := NewKeyStore([]KeyEntry{{Name: "tester", SHA256: hashOf(testKey)}})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(upstream)
	cfg := Config{
		Upstream:        u,
		Models:          parseModels(strings.Join(models, ",")),
		MaxBody:         1024,
		UpstreamTimeout: 2 * time.Second,
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewGateway(cfg, keys, NewLimiter(0.001, burst), log)
}

func do(h http.Handler, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

const okBody = `{"model":"qwen3-vl:8b","messages":[{"role":"user","content":"hi"}]}`

func TestRejectsMissingKey(t *testing.T) {
	up := newFakeOllama(t)
	rr := do(newTestGateway(t, up.srv.URL, 5), "/api/chat", "", okBody)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rr.Code)
	}
	if up.calls != 0 {
		t.Fatal("upstream was called without a key")
	}
}

func TestRejectsWrongKey(t *testing.T) {
	up := newFakeOllama(t)
	rr := do(newTestGateway(t, up.srv.URL, 5), "/api/chat", "wrong", okBody)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rr.Code)
	}
}

func TestForwardsWithoutLeakingKey(t *testing.T) {
	up := newFakeOllama(t)
	rr := do(newTestGateway(t, up.srv.URL, 5), "/api/chat", testKey, okBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: %s", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), `"content":"hi"`) {
		t.Fatalf("unexpected body: %s", rr.Body)
	}
	if up.lastAuth != "" {
		t.Fatalf("client key reached upstream: %q", up.lastAuth)
	}
}

func TestBlocksUnlistedEndpoint(t *testing.T) {
	up := newFakeOllama(t)
	rr := do(newTestGateway(t, up.srv.URL, 5), "/api/pull", testKey, `{"model":"x"}`)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", rr.Code)
	}
	if up.calls != 0 {
		t.Fatal("blocked endpoint reached upstream")
	}
}

func TestBlocksModelNotOnAllowlist(t *testing.T) {
	up := newFakeOllama(t)
	h := newTestGateway(t, up.srv.URL, 5, "gemma3:4b")
	rr := do(h, "/api/chat", testKey, okBody)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("got %d, want 403", rr.Code)
	}
}

func TestRejectsOversizedBody(t *testing.T) {
	up := newFakeOllama(t)
	big := `{"model":"m","prompt":"` + strings.Repeat("a", 2048) + `"}`
	rr := do(newTestGateway(t, up.srv.URL, 5), "/api/generate", testKey, big)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", rr.Code)
	}
}

func TestRateLimitsPerKey(t *testing.T) {
	up := newFakeOllama(t)
	h := newTestGateway(t, up.srv.URL, 2)
	for i := 0; i < 2; i++ {
		if rr := do(h, "/api/chat", testKey, okBody); rr.Code != http.StatusOK {
			t.Fatalf("request %d: got %d, want 200", i+1, rr.Code)
		}
	}
	rr := do(h, "/api/chat", testKey, okBody)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", rr.Code)
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
}

func TestReportsUpstreamDown(t *testing.T) {
	up := newFakeOllama(t)
	addr := up.srv.URL
	up.srv.Close()
	rr := do(newTestGateway(t, addr, 5), "/api/chat", testKey, okBody)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("got %d, want 502", rr.Code)
	}
}

func TestKeyStoreRejectsBadHash(t *testing.T) {
	if _, err := NewKeyStore([]KeyEntry{{Name: "x", SHA256: "abc"}}); err == nil {
		t.Fatal("expected an error for a short hash")
	}
}
