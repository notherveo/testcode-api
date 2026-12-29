#!/bin/sh
# Starts one wireproxy userspace WireGuard tunnel per Surfshark .conf profile,
# each exposing a local SOCKS5 port (base 1080, +1 per sorted profile).
# opencode2api dials these ports as its egress pool.
set -eu
export LC_ALL=C

CONF_DIR="${SURFSHARK_CONF_DIR:-/configs}"
BASE_PORT="${SURFSHARK_BASE_PORT:-1080}"
RUN_DIR="${WIREPROXY_RUN_DIR:-/run/wireproxy}"
BIN="${WIREPROXY_BIN:-/usr/local/bin/wireproxy}"

mkdir -p "$RUN_DIR"

# Collect profiles in deterministic (C-locale) order so port N maps to the N-th
# filename in setup.sh's generated OPENCODE2API_SOCKS5_ADDR list.
set --
for f in "$CONF_DIR"/*.conf; do
  [ -f "$f" ] || continue
  set -- "$@" "$f"
done

if [ "$#" -eq 0 ]; then
  echo "[surfshark-egress] no .conf files found in $CONF_DIR" >&2
  exit 1
fi

if [ ! -x "$BIN" ]; then
  echo "[surfshark-egress] wireproxy binary not found at $BIN" >&2
  exit 1
fi

start_one() {
  conf="$1"
  port="$2"
  name=$(basename "$conf" .conf)
  out="$RUN_DIR/$name.conf"
  {
    cat "$conf"
    printf '\n[Socks5]\nBindAddress = 0.0.0.0:%s\n' "$port"
  } > "$out"
  chmod 600 "$out"
  "$BIN" -c "$out" -s >/dev/null 2>&1 &
  echo $! > "$RUN_DIR/$name.pid"
  echo "[surfshark-egress] $name -> socks5 0.0.0.0:$port (pid $!)"
}

idx=0
for conf in "$@"; do
  start_one "$conf" "$((BASE_PORT + idx))"
  idx=$((idx + 1))
done

term_handler() {
  echo "[surfshark-egress] stopping"
  for p in "$RUN_DIR"/*.pid; do
    [ -f "$p" ] || continue
    kill "$(cat "$p")" 2>/dev/null || true
  done
  exit 0
}
trap term_handler TERM INT

while :; do
  sleep 5
  idx=0
  for conf in "$@"; do
    port=$((BASE_PORT + idx))
    name=$(basename "$conf" .conf)
    pidfile="$RUN_DIR/$name.pid"
    pid=$(cat "$pidfile" 2>/dev/null || true)
    if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then
      echo "[surfshark-egress] restarting $name"
      start_one "$conf" "$port"
    fi
    idx=$((idx + 1))
  done
done
