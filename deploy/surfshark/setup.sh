#!/usr/bin/env bash
# Run on the VPS from the testcode-api checkout:
#   cd testcode-api/deploy/surfshark && bash setup.sh
# Never run this on a local workstation unless that is the VPS.
set -euo pipefail
cd "$(dirname "$0")"

CONF_DIR="${SURFSHARK_CONF_DIR:-./configs}"
HOST="${SURFSHARK_HOST:-surfshark-egress}"
BASE_PORT="${SURFSHARK_BASE_PORT:-1080}"
ENV_FILE=".env"
COMPOSE_FILE="compose.surfshark.yml"

die() { echo "[surfshark-setup] $*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || die "docker is not installed on this VPS; install Docker first, then rerun."
docker compose version >/dev/null 2>&1 || die "docker compose v2 is required (docker compose version failed)."

shopt -s nullglob
confs=("$CONF_DIR"/*.conf)
shopt -u nullglob
if [ "${#confs[@]}" -eq 0 ]; then
  cat >&2 <<EOF
[surfshark-setup] no Surfshark WireGuard .conf files in $CONF_DIR
Download them on the VPS:
  1) log in at my.surfshark.com -> VPN -> Manual setup -> Desktop or mobile -> WireGuard
  2) create/register a key pair, then download one .conf per location (nl, de, us, ...)
  3) copy them into $(pwd)/configs/
More locations = more exits = better round-robin spread.
EOF
  exit 1
fi

# Same deterministic order the egress entrypoint uses (C-locale glob).
mapfile -t sorted < <(for f in "${confs[@]}"; do printf '%s\n' "$f"; done | LC_ALL=C sort)
addrs=()
for i in "${!sorted[@]}"; do
  addrs+=("${HOST}:$((BASE_PORT + i))")
done
joined=$(IFS=,; echo "${addrs[*]}")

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
fi
if ! grep -q '^OPENCODE2API_PASSWORD=' "$ENV_FILE"; then
  if command -v openssl >/dev/null 2>&1; then
    pw=$(openssl rand -hex 16)
  else
    pw=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
  fi
  upsert OPENCODE2API_PASSWORD "$pw"
  echo "[surfshark-setup] generated OPENCODE2API_PASSWORD in $ENV_FILE"
fi
if ! grep -q '^OPENCODE2API_API_KEYS=' "$ENV_FILE"; then
  if command -v openssl >/dev/null 2>&1; then
    apikey="rhq_$(openssl rand -hex 20)"
  else
    apikey="rhq_$(head -c 20 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  fi
  upsert OPENCODE2API_API_KEYS "$apikey"
  echo "[surfshark-setup] generated OPENCODE2API_API_KEYS in $ENV_FILE"
fi
upsert OPENCODE2API_REQUIRE_API_KEY "${OPENCODE2API_REQUIRE_API_KEY:-true}"
upsert OPENCODE2API_DEFAULT_REASONING_EFFORT "${OPENCODE2API_DEFAULT_REASONING_EFFORT:-medium}"
upsert OPENCODE2API_MAX_TOKENS_CAP "${OPENCODE2API_MAX_TOKENS_CAP:-4096}"
upsert OPENCODE2API_BOT_MODE "${OPENCODE2API_BOT_MODE:-true}"
upsert OPENCODE2API_HTTP_PORT "${OPENCODE2API_HTTP_PORT:-8000}"
if [ -n "${OPENCODE2API_DISCORD_WEBHOOK:-}" ]; then
  upsert OPENCODE2API_DISCORD_WEBHOOK "$OPENCODE2API_DISCORD_WEBHOOK"
fi
upsert OPENCODE2API_SOCKS5_ADDR "$joined"

echo "[surfshark-setup] ${#sorted[@]} Surfshark profile(s) -> $joined"
docker compose --env-file "$ENV_FILE" -f "$COMPOSE_FILE" up -d --build --force-recreate

port=$(grep '^OPENCODE2API_HTTP_PORT=' "$ENV_FILE" | tail -n1 | cut -d= -f2)
port="${port:-8000}"
for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${port}/health" >/dev/null 2>&1; then
    echo "[surfshark-setup] opencode2api is healthy on 127.0.0.1:${port}"
    echo "[surfshark-setup] admin password: $(grep '^OPENCODE2API_PASSWORD=' "$ENV_FILE" | tail -n1 | cut -d= -f2-)"
    echo "[surfshark-setup] bot API key(s): $(grep '^OPENCODE2API_API_KEYS=' "$ENV_FILE" | tail -n1 | cut -d= -f2-)"
    exit 0
  fi
  sleep 2
done
die "opencode2api did not become healthy; check: docker compose --env-file $ENV_FILE -f $COMPOSE_FILE logs"
