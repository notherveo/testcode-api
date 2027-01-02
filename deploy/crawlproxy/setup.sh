#!/usr/bin/env bash
# Run on the VPS from the testcode-api checkout:
#   cd testcode-api/deploy/crawlproxy && \
#     CRAWL_PROXY='host:port:user:pass' bash setup.sh
# or pass the full URL:
#   CRAWL_PROXY_URL='http://user:pass@host:port' bash setup.sh
# Never run this on a local workstation unless that is the VPS.
set -euo pipefail
cd "$(dirname "$0")"

ENV_FILE=".env"
COMPOSE_FILE="compose.crawlproxy.yml"
PROJECT="crawlproxy"

die() { echo "[crawlproxy-setup] $*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || die "docker is not installed on this VPS; install Docker first, then rerun."
docker compose version >/dev/null 2>&1 || die "docker compose v2 is required (docker compose version failed)."

# Resolve the rotating proxy URL: explicit URL > host:port:user:pass > .env
proxy_url="${CRAWL_PROXY_URL:-}"
if [ -z "$proxy_url" ] && [ -n "${CRAWL_PROXY:-}" ]; then
    IFS=: read -r p_host p_port p_user p_pass <<< "$CRAWL_PROXY"
    if [ -z "${p_host:-}" ] || [ -z "${p_port:-}" ] || [ -z "${p_user:-}" ] || [ -z "${p_pass:-}" ]; then
        die "CRAWL_PROXY must look like host:port:user:pass"
    fi
    proxy_url="http://${p_user}:${p_pass}@${p_host}:${p_port}"
fi
if [ -z "$proxy_url" ] && [ -f "$ENV_FILE" ]; then
    proxy_url=$(grep '^CRAWL_PROXY_URL=' "$ENV_FILE" | tail -n1 | cut -d= -f2- || true)
fi
[ -n "$proxy_url" ] || die "set CRAWL_PROXY='host:port:user:pass' or CRAWL_PROXY_URL='http://user:pass@host:port'"
case "$proxy_url" in
    http://*|https://*) ;;
    *) die "proxy URL must start with http:// or https://" ;;
esac

upsert() {
    local key="$1" value="$2" tmp
    tmp=$(mktemp)
    if [ -f "$ENV_FILE" ]; then
        grep -v "^${key}=" "$ENV_FILE" > "$tmp" || true
    fi
    printf '%s=%s\n' "$key" "$value" >> "$tmp"
    mv "$tmp" "$ENV_FILE"
}

if [ ! -f "$ENV_FILE" ]; then
    touch "$ENV_FILE"
    chmod 600 "$ENV_FILE"
fi
if ! grep -q '^OPENCODE2API_PASSWORD=' "$ENV_FILE"; then
    if command -v openssl >/dev/null 2>&1; then
        pw=$(openssl rand -hex 16)
    else
        pw=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
    fi
    upsert OPENCODE2API_PASSWORD "$pw"
    echo "[crawlproxy-setup] generated OPENCODE2API_PASSWORD in $ENV_FILE"
fi
if ! grep -q '^OPENCODE2API_API_KEYS=' "$ENV_FILE"; then
    if command -v openssl >/dev/null 2>&1; then
        apikey="rhq_$(openssl rand -hex 20)"
    else
        apikey="rhq_$(head -c 20 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    fi
    upsert OPENCODE2API_API_KEYS "$apikey"
    echo "[crawlproxy-setup] generated OPENCODE2API_API_KEYS in $ENV_FILE"
fi
upsert CRAWL_PROXY_URL "$proxy_url"
upsert OPENCODE2API_REQUIRE_API_KEY "${OPENCODE2API_REQUIRE_API_KEY:-true}"
upsert OPENCODE2API_DEFAULT_REASONING_EFFORT "${OPENCODE2API_DEFAULT_REASONING_EFFORT:-medium}"
upsert OPENCODE2API_MAX_TOKENS_CAP "${OPENCODE2API_MAX_TOKENS_CAP:-4096}"
upsert OPENCODE2API_BOT_MODE "${OPENCODE2API_BOT_MODE:-true}"
upsert OPENCODE2API_HTTP_PORT "${OPENCODE2API_HTTP_PORT:-8000}"
if [ -n "${OPENCODE2API_DISCORD_WEBHOOK:-}" ]; then
    upsert OPENCODE2API_DISCORD_WEBHOOK "$OPENCODE2API_DISCORD_WEBHOOK"
fi

# container_name is fixed, so a running Surfshark stack collides on port/name.
if docker inspect opencode2api >/dev/null 2>&1; then
    proj=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' opencode2api 2>/dev/null || true)
    if [ "$proj" != "$PROJECT" ]; then
        die "container 'opencode2api' belongs to compose project '${proj:-unknown}', not '${PROJECT}'. Stop that stack first (for Surfshark: cd ../surfshark && docker compose --env-file .env -f compose.surfshark.yml down), then rerun."
    fi
fi

docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE" up -d --build --force-recreate

# Host-side reachability probe through the same upstream the container uses.
if command -v curl >/dev/null 2>&1; then
    if code=$(curl -sS --max-time 15 -x "$proxy_url" -o /dev/null -w '%{http_code}' https://example.com 2>/dev/null); then
        echo "[crawlproxy-setup] rotating proxy reachable (https://example.com -> HTTP $code)"
    else
        echo "[crawlproxy-setup] WARN: proxy probe from host failed; verify CRAWL_PROXY_URL" >&2
    fi
fi

port=$(grep '^OPENCODE2API_HTTP_PORT=' "$ENV_FILE" | tail -n1 | cut -d= -f2)
port="${port:-8000}"
for _ in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:${port}/health" >/dev/null 2>&1; then
        echo "[crawlproxy-setup] opencode2api is healthy on 127.0.0.1:${port}"
        echo "[crawlproxy-setup] admin password: $(grep '^OPENCODE2API_PASSWORD=' "$ENV_FILE" | tail -n1 | cut -d= -f2-)"
        echo "[crawlproxy-setup] bot API key(s): $(grep '^OPENCODE2API_API_KEYS=' "$ENV_FILE" | tail -n1 | cut -d= -f2-)"
        exit 0
    fi
    sleep 2
done
die "opencode2api did not become healthy; check: docker compose --env-file $ENV_FILE -f $COMPOSE_FILE logs"
