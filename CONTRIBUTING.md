# Contributing to Pulse

Pull requests and bug reports are welcome. Pulse is kept small on purpose, so the fastest way to get a change merged is to keep it focused, tested, and aligned with the existing single-binary architecture.

## Prerequisites

- Go 1.24+ with CGo enabled
- Node.js 20+ (only for running the zero-dependency `web/test-sdk.mjs` test suite)
- **Linux**: `libx264-dev`, `libx11-dev`, `libxext-dev`, `libxdamage-dev`, `libxfixes-dev`, `libxrandr-dev`, `libxtst-dev`, `pkg-config`, and optionally `libopus0` and `xsel`/`xclip`
- **macOS**: Xcode Command Line Tools on Apple Silicon (macOS 14+)

## Development workflow

1. Edit the browser client only inside `web/`. Never edit `server/linux/webui/` or `server/macos/webui/` by hand.
2. Run `make sync-sdk` after any change in `web/` so both Go `//go:embed` directories stay identical to `web/`.
3. Build and run the test suite:

```bash
make sync-sdk
make build
make test
```

On Linux without an active display, wrap Go tests in `xvfb-run`:

```bash
cd server/linux && xvfb-run -a go test -race ./...
```

## Architecture rules

- **Zero pixel WASM in the browser.** Video decoding stays on native browser `WebCodecs`. The only WASM file is the 12.36 KiB Blood Cauchy FEC decoder (`pulse-fec.wasm`), and it stays optional with a pure JS fallback.
- **One client SDK for every host.** Both `server/linux` and `server/macos` speak the exact same wire headers (`0x06` video, `0x04` 20-byte audio, `0x09` cursor, `0x53` FEC) and embed the exact same 5 files from `web/`.
- **Keep `web/pulse-video-worker.js` under 420 lines.** `web/test-sdk.mjs` enforces this budget in CI so the worker stays readable and fast to parse.
- **Safe defaults.** Experimental perception tricks (`scrollTimewarp`, `localEcho`, `autoResize`) stay off by default unless explicitly opted in. Remote audio starts muted until user interaction. On macOS, input injection stays disabled (`--allow-input=false`) unless explicitly enabled.

## Testing expectations

- Go changes must pass `go test -race ./...` in the affected module (`server/linux`, `server/linux-gpu`, or `server/macos`).
- C changes in `server/linux/v8_engine.c` must compile cleanly under `-std=c11 -Wall -Wextra -Werror` and pass the standalone selftest:

```bash
cc -std=c11 -O2 -Wall -Wextra -Werror -DV8_NO_X11 -DV8_SELFTEST_MAIN \
  server/linux/v8_engine.c -Iserver/linux -lx264 -lm -o /tmp/v8_selftest
/tmp/v8_selftest
```

- Client SDK changes must pass `node web/test-sdk.mjs` and `make check-sdk-sync`.
