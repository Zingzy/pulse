# Security policy

## Security model

Pulse streams a live desktop and can optionally inject keyboard, mouse, and clipboard events into the host OS. Treat a Pulse endpoint with the same care as SSH or VNC.

- **Authentication**: pass `--token <secret>` (or let Pulse generate one) whenever exposing the server outside `127.0.0.1`. Pulse exchanges `?token=` for an `HttpOnly` session cookie (`SameSite=None; Secure` when served over HTTPS or behind an `X-Forwarded-Proto: https` reverse proxy).
- **Input injection on macOS**: `server/macos` defaults to `--allow-input=false` (view-only) and never bypasses macOS Screen Recording or Accessibility TCC prompts.
- **Network binding**: bind to `127.0.0.1` or a private overlay network (Tailscale, WireGuard, or an authenticated reverse proxy) unless you specifically intend to accept remote connections.
- **Self-signed WebTransport certificates**: Pulse generates an ephemeral 14-day ECDSA certificate for HTTP/3 WebTransport and pins its SHA-256 hash via `/wt-cert-hash`. Do not disable certificate verification in production clients.

## Reporting a vulnerability

If you find a security issue, please do not open a public GitHub issue with exploit details.

Instead, use GitHub's private vulnerability reporting ("Security" tab -> "Report a vulnerability") on this repository, and include:

- Affected component (`server/linux`, `server/macos`, `web/`, or `fec/`)
- Reproduction steps or a minimal proof of concept
- Expected vs actual security boundary behavior

You can expect an acknowledgment within 72 hours.
