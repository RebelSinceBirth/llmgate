# llmgate

A small authenticated gateway in front of a local [Ollama](https://ollama.com) server, written in Go with only the standard library.

Ollama has no authentication. Anything that can reach its port can run any model, pull new ones or delete them. llmgate sits in front of it so that apps can use local models without getting the whole Ollama API.

## What it does

- **API keys.** Each client gets its own key. Only the SHA-256 of each key is stored, and keys are compared in constant time.
- **Endpoint allowlist.** Only `POST /api/chat` and `POST /api/generate` are forwarded. Model management endpoints stay private to the host.
- **Model allowlist.** Optionally limit which models clients may call.
- **Per-key rate limit.** A token bucket per key; over the limit returns `429` with `Retry-After`.
- **Request limits.** Request bodies have a size cap, and every upstream call has a timeout. If the client disconnects, the upstream call is cancelled.
- **Streaming.** Ollama's streamed replies are passed through and flushed chunk by chunk, so tokens arrive as they are generated.
- **No header leakage.** A fresh request is built for Ollama, so the client's `Authorization` header never reaches it.
- **Logging.** One JSON log line per request: key name, model, path, status, bytes and latency. Prompts, replies and keys are never logged.
- **Clean errors.** Every failure returns JSON like `{"error":{"code":"rate_limited","message":"..."}}`, with `502` when Ollama is down and `504` when it is too slow.

## Run it

Requires Go 1.22 or later and a running Ollama server.

```bash
# 1. Make a key and store only its hash
KEY=$(openssl rand -hex 32)
echo "Your key (save it now, it is not stored): $KEY"
HASH=$(printf '%s' "$KEY" | sha256sum | cut -d' ' -f1)
printf '[{"name":"my-laptop","sha256":"%s"}]\n' "$HASH" > keys.json
chmod 600 keys.json

# 2. Build and run
go build -o llmgate .
./llmgate -keys keys.json -models "gemma3:4b"

# 3. Call it
curl -s http://127.0.0.1:8120/api/chat \
  -H "Authorization: Bearer $KEY" \
  -d '{"model":"gemma3:4b","messages":[{"role":"user","content":"Say hi"}],"stream":false}'
```

## Options

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8120` | Address to listen on |
| `-upstream` | `http://127.0.0.1:11434` | Ollama base URL |
| `-keys` | `keys.json` | Hashed keys file |
| `-models` | empty (all) | Comma-separated model allowlist |
| `-rate` | `1` | Requests per second per key |
| `-burst` | `5` | Requests a key may make at once |
| `-max-body` | `1048576` | Largest request body, in bytes |
| `-timeout` | `2m` | Longest an upstream call may run |

## Tests

```bash
go test ./...
```

The tests run against a fake Ollama server and cover missing and wrong keys, key leakage upstream, blocked endpoints, the model allowlist, oversized bodies, rate limiting and an unreachable upstream.

## Deploying

llmgate listens on localhost by default. To reach it from another machine, put it behind TLS, for example a reverse proxy or a tunnel, rather than exposing the port directly.
