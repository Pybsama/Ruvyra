# Deploying Ruvyra

This guide takes you from one Linux server to a production setup: TLS, TURN for restrictive networks, several servers sharing the load, and the recording and AI workers. For trying Ruvyra on a laptop, use the README instead.

## 1. What you need

- A Linux server (any distribution with Docker Engine and the compose plugin). 2 CPU cores and 2 GB of memory are enough to start. One core forwards roughly 50,000 media packets per second, which is about one 50-person audio call or a handful of small video calls.
- A **public IP address** on that server, and a **DNS name** pointing to it (for example `rtc.example.com`).
- These ports reachable from the internet:

| Port | Protocol | Used for |
|---|---|---|
| 443 | TCP | HTTPS/WSS: signaling, server API, workers (Caddy) |
| 80 | TCP | certificate issuance (Caddy, Let's Encrypt HTTP challenge) |
| 7882 | UDP | media (all calls share this one port) |
| 7881 | TCP | media fallback when UDP is blocked |
| 3478 | UDP | TURN (optional, section 4) |
| 5349 | TCP | TURN over TLS (optional, section 4) |
| 30000–40000 | UDP | TURN relay ports (only with TURN) |

Keep everything else closed. In particular, don't expose port 7880 directly (Caddy serves it), Redis, or the metrics and profiling ports.

## 2. One server with TLS

1. Get the code onto the server and create the settings file:
   ```bash
   cp deploy/.env.example deploy/.env
   ```
2. Edit `deploy/.env`:
   - `RUVYRA_API_KEY`: any name, for example `APIprod1`.
   - `RUVYRA_API_SECRET`: at least 32 characters. Generate one with `openssl rand -base64 32`.
   - `RUVYRA_NODE_IP`: the server's public IP. Clients send media to this address.
   - `RUVYRA_DOMAIN`: the DNS name, for example `rtc.example.com`.
3. Start it:
   ```bash
   docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.prod.yml up -d --build
   ```
4. Check it:
   - `curl https://rtc.example.com/` answers `Ruvyra OK`.
   - `docker compose -f deploy/docker-compose.yml logs ruvyra` shows a `webrtc configured` line with your `node_ip` and a `udp mux` line with `send_sockets` (more than 1 on a multi-core Linux host).
   - Run a short call with simulated participants from any machine (it checks joins, media delivery, loss and latency, and prints PASS or FAIL):
     ```bash
     scripts/dgo.sh run ./cmd/cli load-test -url https://rtc.example.com \
       -api-key "$RUVYRA_API_KEY" -api-secret "$RUVYRA_API_SECRET" -rooms 1 -publishers 3 -duration 15s
     ```
   - Or join from two real devices with the meeting app: add `--profile demo` to the start command; it is served on port 8080 of the server.

What the production override (`deploy/docker-compose.prod.yml`) changes compared with the laptop setup:
- **Host networking** for the server: media doesn't go through Docker's NAT and port proxy, which costs throughput (on Docker Desktop each packet costs about 5× more CPU to send and the path saturates early).
- The HTTP port 7880 is bound to `127.0.0.1` and **Caddy** (`deploy/Caddyfile.example`) serves it as `https://` and `wss://` on port 443, with a certificate it obtains and renews automatically. `/metrics` and `/internal/*` are not served publicly.
- Workers and the demo app connect through `wss://<domain>` like any client.

**Apps and tokens.** Your backend creates join tokens with the API key and secret (Go: `sdks/go/ruvyra`, or any JWT library following [API.md](API.md#access-tokens)). Clients connect to `wss://rtc.example.com`. Never ship the secret to browsers or phones.

## 3. Configuration

Settings come from `deploy/ruvyra.yaml` (every option is listed in [Architecture.md §12](Architecture.md#12-configuration-pkgconfig)), with environment overrides: `RUVYRA_KEYS`, `RUVYRA_NODE_IP`, `RUVYRA_REDIS_ADDRESS`, `RUVYRA_REDIS_PASSWORD`, `RUVYRA_PORT`, `RUVYRA_LOG_LEVEL`, `RUVYRA_WEBHOOK_URLS`, `RUVYRA_PPROF_PORT`.

Options worth reviewing for production:

| Option | Default | Notes |
|---|---|---|
| `keys` / `key_file` | – | Several keys can be active at once (rotate by adding the new key, moving apps over, removing the old one). A `key_file` must not be readable by other users. |
| `rtc.node_ip` | – | The public IP. Required behind NAT (cloud VMs, Docker). |
| `rtc.udp_port` | 7882 | All media on one UDP port. On Linux several sockets share it for sending (`rtc.udp_send_sockets`, default one per CPU up to 8). Set `udp_port: 0` with `port_range_start/end` to use one port per connection instead (open that whole range). |
| `room.auto_create` | true | `false`: only rooms created through the API can be joined. |
| `room.max_participants` | 0 (no limit) | Per-room cap; can also be set per room through the API. |
| `limits.*` | see §12 | Tracks per participant, data packet size, metadata and attributes size. |
| `webhook.urls`, `webhook.api_key` | – | Signed event notifications to your backend ([API.md](API.md#webhooks)). |
| `prometheus.port` | 0 | 0 serves `/metrics` on 7880 (Caddy blocks it publicly). Set a port to serve it on its own listener for your Prometheus, and keep that port private. |
| `shutdown_timeout` | 30s | How long a stopping server keeps calls running (drain, README). Give Docker more time (`stop_grace_period: 45s` is set). |
| `pprof_port` | 0 (off) | Go profiling for investigations only. Never publish it. |

**Operating system tuning (Linux).** The server asks for 4 MiB UDP socket buffers. The kernel caps them at `net.core.rmem_max` and `net.core.wmem_max`, which are often 208 KB. Raise them, or a busy server drops packets in the kernel:
```bash
sudo sysctl -w net.core.rmem_max=4194304 net.core.wmem_max=4194304
echo -e "net.core.rmem_max=4194304\nnet.core.wmem_max=4194304" | sudo tee /etc/sysctl.d/90-ruvyra.conf
```
Check for drops with `grep -A1 Udp: /proc/net/snmp` (`RcvbufErrors`, `SndbufErrors`).

## 4. TURN: users behind strict firewalls

Most users connect directly over UDP, or over TCP 7881 when UDP is blocked. Networks that allow only web traffic (some offices, hotels, schools) need TURN, a relay that runs inside the server.

1. Enable it in `deploy/ruvyra.yaml`:
   ```yaml
   turn:
     enabled: true
     domain: turn.example.com     # DNS name clients use; defaults to node_ip
     udp_port: 3478
     tls_port: 5349               # TURN over TLS: needs a certificate for `domain`
     cert_file: /etc/ruvyra/turn.crt
     key_file: /etc/ruvyra/turn.key
     relay_range_start: 30000
     relay_range_end: 40000
   ```
2. Mount the certificate files into the `ruvyra` container (add them under `volumes:` in your override). Caddy's certificates live in the `caddy-data` volume under `caddy/certificates/`; copying them out (and again after renewals) or using a separate certbot certificate both work.
3. Open 3478/udp, 5349/tcp and the relay range 30000–40000/udp.

Clients receive TURN addresses and short-lived credentials in the join response automatically. The relay refuses to forward to private, loopback and link-local addresses, so it can't be used to reach your internal network. To make TURN/TLS work on networks that allow only port 443, run it on a separate IP address with `tls_port: 443`.

## 5. Several servers

Servers that share one Redis act as a single service: each call runs on one server (chosen by load), and any server accepts any user or API call, passing it to the right one.

1. Run Redis on a private network, with a password (and TLS if it crosses machines). Set on every server:
   ```yaml
   redis:
     address: 10.0.0.5:6379
     password: "<redis password>"   # or RUVYRA_REDIS_PASSWORD
     use_tls: false
   ```
2. Every server needs **the same API keys**, its **own public IP** (`node_ip`), and must reach the other servers on their **private address, port 7880**. In the production override the server listens on 127.0.0.1 only; for a cluster change `--bind 127.0.0.1` to `--bind 127.0.0.1,<this server's private IP>` and allow 7880 between the servers (and only between them).
3. Requests between servers are signed with `internal_secret` (default: derived from the API secret). Set it explicitly when you rotate keys, so the servers keep trusting each other during the rotation.
4. Put all servers behind one DNS name or load balancer for 443. `/readyz` returns 503 while a server drains, so the load balancer stops sending new users to it. Media doesn't go through the load balancer: each server announces its own IP.

Rolling upgrade: stop one server (`docker compose stop ruvyra`). It drains: calls on it keep running for up to `shutdown_timeout`, new calls go to the other servers, and when it exits the remaining calls are told to reconnect, which places them elsewhere. Start the new version and continue with the next server.

Limits: agent dispatches are kept on the server that hosts the call, so every server needs its own agent workers (ADR-029).

## 6. Recording and AI agents

Both are separate worker processes that connect to the server like clients (`/worker`, authenticated with the API key). Scale them independently.

- **Recording / live streaming** (`--profile egress`): composite recordings need a lot of CPU (Chromium + ffmpeg); plan roughly one core per simultaneous composite recording and measure with your own layouts. Files go to `deploy/recordings` or to S3 (`RUVYRA_S3_*` in `.env`). RTMP stream keys and S3 secrets are never logged or returned by the API.
- **Voice assistant** (`--profile agents`): needs `OPENAI_API_KEY`. Each running assistant holds one OpenAI Realtime session.

```bash
docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.prod.yml --profile egress --profile agents up -d --build
docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.prod.yml up -d --scale egress=3   # more recorders
```

## 7. Monitoring

- `GET /healthz` (process alive) and `GET /readyz` (accepting new calls; 503 while draining).
- Prometheus metrics (`/metrics`, all prefixed `ruvyra_`): rooms, participants and tracks; packets and bytes in and out; NACKs and keyframe requests; packet loss and bandwidth-estimate histograms (`bwe_bps`, `bwe_drops_total`); webhook deliveries; running recordings; agent jobs. Alert on: `readyz` failing, `packets_total{direction="in"}` flat while participants are connected, a rising `packet_loss_ratio`, and host UDP `RcvbufErrors`.
- Logs are JSON lines on stderr outside development mode (`log_level: info`; `docker compose logs ruvyra`). Tokens, secrets and stream keys are never logged.

## 8. Security checklist

- [ ] `development: false` and no `--dev` flag (dev mode accepts the public `devkey`/`secret` and serves a test page).
- [ ] Secrets are at least 32 random characters, kept in `deploy/.env` or a key file readable only by the server user, and never committed.
- [ ] Port 7880 is reachable only through Caddy (or your own TLS proxy); `/metrics`, `/internal/*`, the Prometheus and pprof ports, and Redis are not reachable from the internet.
- [ ] Tokens are minted by your backend with the narrowest grants (a participant needs `room_join` for one room; only your backend gets `room_admin`, `room_create`, `room_record`) and short lifetimes.
- [ ] Webhook receivers verify the signature (the Go SDK's `WebhookReceiver` does).
- [ ] The host's UDP buffer limits are raised (section 3).
- [ ] Images are rebuilt when a security release of Go or a dependency comes out (`govulncheck` runs in CI).

More detail on the threat model: [Security.md](Security.md).
