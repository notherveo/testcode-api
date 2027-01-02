# Rotating HTTP proxy egress (VPS deployment)

Replaces the Surfshark WireGuard egress pool (`deploy/surfshark`) with one
rotating HTTP proxy. The gateway sends every HTTPS upstream request through
`HTTPS_PROXY` (HTTP CONNECT + Basic auth) and the upstream rotates the exit IP
per tunnel; a 429/5xx retry closes idle connections, forcing a fresh tunnel on
a new exit.

## Files

- `compose.crawlproxy.yml` — gateway container with `HTTPS_PROXY` / `HTTP_PROXY`
  from `CRAWL_PROXY_URL`, and `OPENCODE2API_SOCKS5_ADDR=""` to clear any stale
  socks5 pool persisted in the `/data` volume.
- `setup.sh` — writes `.env` (proxy URL, admin password, bot API key), builds
  and starts the stack, checks health.

## Setup (all commands run on the VPS)

1. Pull the updated checkout:

   ```bash
   cd ~/testcode-api && git pull
   ```

2. If the Surfshark stack is running, stop it first (same container name/port):

   ```bash
   cd ~/testcode-api/deploy/surfshark
   docker compose --env-file .env -f compose.surfshark.yml down
   ```

3. Start the crawlproxy stack:

   ```bash
   cd ~/testcode-api/deploy/crawlproxy
   CRAWL_PROXY='v6d.crawlproxies.com:50:user:pass' bash setup.sh
   ```

   `CRAWL_PROXY` is `host:port:user:pass`. To reuse an existing `.env`, just run
   `bash setup.sh` again — `CRAWL_PROXY_URL` is read from it.
   Credentials can also be passed as `CRAWL_PROXY_URL='http://user:pass@host:port'`.

4. Verify egress:

   ```bash
   curl -s http://127.0.0.1:8000/health
   curl -s http://127.0.0.1:8000/v1/models | head
   docker compose --env-file .env -f compose.crawlproxy.yml logs -f opencode2api
   ```

## Notes

- The new stack uses its own volume (`crawlproxy_opencode2api-data`); the
  Surfshark volume (`surfshark_opencode2api-data`) is left untouched.
- Changing the proxy later: rerun `setup.sh` with a new `CRAWL_PROXY_URL`
  (it upserts the value and recreates the container).
- Host-level proxy env (`/etc/environment`, `docker.service.d`) is not
  needed and not touched; only the gateway container dials through the proxy.
