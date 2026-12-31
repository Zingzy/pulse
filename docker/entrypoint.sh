#!/usr/bin/env bash
set -euo pipefail

export DISPLAY=:99
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/tmp/xdg-runtime}"
mkdir -p "$XDG_RUNTIME_DIR"

GEOMETRY="${PULSE_GEOMETRY:-1280x720}"
PORT="${PULSE_PORT:-8080}"
WT_PORT="${PULSE_WT_PORT:-8443}"

Xvfb :99 -screen 0 "${GEOMETRY}x24" \
  -ac \
  +extension MIT-SHM \
  +extension DAMAGE \
  +extension XFIXES \
  +extension RANDR \
  +extension XTEST \
  -nolisten tcp &
XVFB_PID=$!

for _ in $(seq 1 50); do
  if [ -S /tmp/.X11-unix/X99 ]; then
    break
  fi
  if ! kill -0 "$XVFB_PID" 2>/dev/null; then
    echo "pulse-entrypoint: Xvfb exited before creating :99" >&2
    exit 1
  fi
  sleep 0.1
done

if [ ! -S /tmp/.X11-unix/X99 ]; then
  echo "pulse-entrypoint: timed out waiting for Xvfb :99" >&2
  exit 1
fi

if command -v xsetroot >/dev/null 2>&1; then
  xsetroot -display :99 -solid "#0f141d" || true
fi

openbox --sm-disable &

if [ "${PULSE_LAUNCH_XTERM:-1}" = "1" ]; then
  xterm -geometry 100x30+40+40 -bg "#0d1117" -fg "#e6edf3" >/dev/null 2>&1 &
fi

exec pulse serve \
  --display :99 \
  --port "$PORT" \
  --wt-port "$WT_PORT" \
  --hide-remote-cursor \
  --adaptive-fec \
  "$@"
