#!/usr/bin/env bash
# agentsExchange process manager: ./run.sh {start|stop|status|logs}
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
BIN="$DIR/bin/agentsExchange"
PIDFILE="$DIR/run.pid"
LOGFILE="$DIR/run.log"
ENVFILE="$DIR/.env"

load_env() {
  if [ -f "$ENVFILE" ]; then
    set -a; . "$ENVFILE"; set +a
  fi
}

is_running() {
  [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null
}

case "${1:-}" in
  start)
    load_env
    if is_running; then
      echo "already running (pid $(cat "$PIDFILE"))"
      exit 0
    fi
    if [ ! -x "$BIN" ]; then
      echo "binary not found: $BIN (run: go build -o bin/agentsExchange ./cmd/server)" >&2
      exit 1
    fi
    # setsid: fully detach from this shell so the server survives session death
    setsid nohup "$BIN" >> "$LOGFILE" 2>&1 &
    echo $! > "$PIDFILE"
    # wait for healthz
    for i in $(seq 1 20); do
      sleep 0.3
      if curl -sf -m 1 http://localhost:5001/healthz >/dev/null 2>&1; then
        echo "started (pid $(cat "$PIDFILE")), healthy: http://localhost:5001/healthz"
        exit 0
      fi
    done
    echo "started but not healthy yet — check $LOGFILE" >&2
    exit 1
    ;;
  stop)
    if is_running; then
      kill "$(cat "$PIDFILE")"
      rm -f "$PIDFILE"
      echo "stopped"
    else
      rm -f "$PIDFILE"
      echo "not running"
    fi
    ;;
  status)
    if is_running; then
      pid=$(cat "$PIDFILE")
      health=$(curl -s -m 2 http://localhost:5001/healthz || echo "unreachable")
      echo "running (pid $pid), healthz: $health"
    else
      echo "not running"
      exit 1
    fi
    ;;
  logs)
    tail -n "${2:-50}" -f "$LOGFILE"
    ;;
  *)
    echo "usage: $0 {start|stop|status|logs [lines]}" >&2
    exit 2
    ;;
esac
