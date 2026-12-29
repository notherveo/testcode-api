# Surfshark egress pool (VPS deployment)

This template replaces the Cloudflare WARP sidecar (`compose.warp.yml`) with
**Surfshark WireGuard** profiles. It is the merged "unlimited" stack:

- `opencode2api` — the HTTP gateway (OpenAI / Responses / Anthropic endpoints).
- `surfshark-egress` — one `wireproxy` per Surfshark WireGuard `.conf`, each
  exposing a local SOCKS5 port inside the Docker network.
- opencode2api uses that SOCKS5 pool with `active_socks5: __round_robin__` and
  `socks5_sticky: true`: sessions stick to an exit for prompt-cache affinity, and
  a repeated upstream 429 invalidates the binding and retries on a different
  Surfshark exit IP. That gives the same "reset limit by rotating IP" behaviour
  without WARP.

## Setup (all commands run on the VPS)

1. Install Docker + compose v2 on the VPS (if not already installed).
2. Clone this repository on the VPS and enter this directory:

   ```bash
   git clone https://github.com/notherveo/testcode-api.git
   cd testcode-api/deploy/surfshark
   ```

3. Download Surfshark WireGuard configs **on the VPS**:

   - Log in at <https://my.surfshark.com> → **VPN → Manual setup → Desktop or mobile → WireGuard**.
   - Create or register a key pair, then download one `.conf` per location
     (for example `nl-ams.conf`, `de-fra.conf`, `us-nyc.conf`). More locations
     give more exit IPs to rotate across.
   - Put the files in `./configs/` and lock them down:

     ```bash
     mkdir -p configs && chmod 700 configs
     # copy the .conf files into configs/
     chmod 600 configs/*.conf
     ```

4. Start the stack:

   ```bash
   bash setup.sh
   ```

   `setup.sh` detects the profiles, generates `.env` with the exact
   `OPENCODE2API_SOCKS5_ADDR` list (`surfshark-egress:1080,surfshark-egress:1081,...`),
   creates a random admin password, builds the images and starts both services.
   It prints the admin password and waits for `/health`.

5. Verify egress is going through Surfshark:

   ```bash
   curl -s http://127.0.0.1:8000/v1/models | head
   docker compose --env-file .env -f compose.surfshark.yml logs -f surfshark-egress
   ```

## Adding or removing locations

Drop/remove `.conf` files in `./configs/`, then rerun `bash setup.sh`.

The egress entrypoint assigns ports in sorted-filename order at start. If you
change the number of profiles after opencode2api already created its config,
either rerun with a fresh data volume or update `socks5_proxies` /
`active_socks5` / `socks5_sticky` in the admin panel:

```bash
docker compose --env-file .env -f compose.surfshark.yml down -v
bash setup.sh
```

## Notes

- Ports `1080+` are **not** published on the host; SOCKS5 is only reachable on
  the Compose network by `opencode2api`.
- The public entrypoint is only `http://<vps>:8000` (set
  `OPENCODE2API_HTTP_PORT` in `.env`). Put HTTPS / access control in front for
  public exposure, and change the admin password.
- A single Surfshark `.conf` also works; `setup.sh` then creates one proxy entry
  and `active_socks5` points at it directly.
- This is the only compose template that uses the multi-address
  `OPENCODE2API_SOCKS5_ADDR` bootstrap (comma-separated list). The image is
  built from this repository's `Dockerfile`, not pulled from GHCR, so it
  includes that change.
