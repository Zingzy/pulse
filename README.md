# Pulse

Pulse is a single-binary remote desktop server and zero-dependency browser client SDK. It streams sharp 4:4:4 desktops straight into native browser WebCodecs over HTTP/3 WebTransport QUIC with a 12.36 KiB Blood Cauchy FEC core, automatic WebSocket fallback, 96 kbps stereo Opus audio, and no TURN server.

- **`2.93 ms` glass-to-glass** at `720p120` on Apple Silicon (`5.12 ms` at `1080p120`, and **`120.5 fps` at native Retina `3024x1964`** using **`1.48%` host CPU**).
- **`1.1 to 5.7 ms` standing queue** over zero-TURN HTTP/3 QUIC (compared to `40 to 91 ms` in WebRTC + TURN stacks like Selkies).
- **True `4:4:4` text in the browser** with **`0 KB` pixel-decoder WASM** (`0.35 ms` Chrome decode, zero `4:2:0` color bleed on 1px colored code).
- **Up to `3.9x` less bandwidth** than standard H.264 `4:2:0` on 60 fps UI (`0.49 Mbps` vs `1.91 Mbps`) and **`2.35x` less** on continuous 60 fps code scroll (`2.04 Mbps` vs `4.80 Mbps`), all CPU-only on a 4-vCPU cloud VM.
- **`0` freezes at `20%` bursty Wi-Fi packet loss** with `0.1%` FEC overhead on clean links, `-83%` smaller recovery spikes via periodic intra-refresh, and `96 kbps` stereo Opus audio.

## Pulse vs other remote desktop tools

| Tool | Browser-native | Sharp 4:4:4 color | Standing queue | Transport | Main catch |
| --- | --- | --- | --- | --- | --- |
| **Pulse** | Yes (`0 KB` pixel WASM) | **Yes (free, default)** | **`1.1 to 5.7 ms`** | HTTP/3 QUIC + Blood FEC (auto `/ws`), **no TURN** | Linux + macOS today (Windows host WIP) |
| **`tembo/voxl`** | Yes | No (`4:2:0` only) | `5 to 14 ms` | WebRTC / WS | Clean ACK flow control, but `4:2:0` smears 1px colored text |
| **Selkies** | Yes | Optional (heavy) | `40 to 91 ms` | WebRTC + TURN | Needs TURN infra, much larger standing jitter buffer |
| **noVNC** | Yes | Lossy JPEG / Tight | High | TCP WebSocket | Blurry on motion, `20+ Mbps` bandwidth bloat, scroll stalls |
| **Parsec** | Limited | Paid tier only | `~10 ms` | Custom UDP | Closed-source, native client, `4:4:4` paywalled |
| **Moonlight / Sunshine** | No (native app) | GPU dependent | `~5 ms` | UDP RTP + FEC | Great LAN gaming, requires native client and desktop GPU |
| **Windows RDP** | Needs gateway | AVC444 (native) | Moderate | TCP / UDP | Great native Windows client, weak Linux and browser story |

## Measured performance

### Linux cloud VM (4 vCPU, CPU-only, `1280x720@60`)

Compared against a standard `MIT-SHM` + `XDamage` + `libx264` `4:2:0` stream on the same 4-vCPU European cloud VM:

| Workload | Standard H.264 `4:2:0` | Pulse (`libx264` High `4:4:4`) | Result |
| --- | --- | --- | --- |
| 60 fps UI & cursor | `1.91 to 2.42 Mbps` | **`0.49 to 0.77 Mbps`** | Up to **`3.9x` less bandwidth** + crisp `4:4:4` |
| 60 fps code scroll | `4.80 Mbps` (smeared text) | **`2.04 Mbps`** (sharp 1px text) | **`2.35x` less bandwidth**, zero color bleed |
| 720p Big Buck Bunny | `3.96 Mbps`, `100` keyframes | **`2.86 Mbps`**, **`1` keyframe** | **`28%` less bandwidth**, tighter `44 ms` p95 pacing |

### Apple Silicon M5 host (`server/macos`, ScreenCaptureKit + Metal `444f` + VideoToolbox)

| Mode | Codec | Measured latency / FPS | Live host CPU |
| --- | --- | --- | --- |
| `1280x720` @ 120 fps | Hardware HEVC `4:4:4` | **`2.93 ms`** glass-to-glass | `< 1%` |
| `1920x1080` @ 120 fps | Hardware HEVC `4:4:4` | **`5.12 ms`** p50 glass-to-glass | `< 1%` |
| Retina `3024x1964` @ 120 fps | Hardware HEVC `4:4:4` (`0.10 ms` Metal `444f`) | **`120.5 fps`** sustained (`3.31 ms` p50 encode) | **`1.48%`** |
| Hardware H.264 decode fix | 3-byte SPS VUI zero-reorder patch | **`138.2 ms` -> `6.28 ms`** | **`22x` faster** Apple HW decode |

### Hostile WAN & audio

| Feature | Condition | Measured result |
| --- | --- | --- |
| Adaptive Blood Cauchy FEC (`12.36 KiB` WASM) | `0%` loss (clean link) | **`0.1%`** parity overhead (vs `20%+` static FEC) |
| Adaptive FEC + periodic intra-refresh | `20%` bursty Wi-Fi packet loss | **`0` freezes** over `100 ms` |
| Periodic intra-refresh on UDP QUIC | Packet drop mid-stream | **`-83.3%`** recovery spike (`82 KB` -> `13.7 KB`), `1199/1199` decoded |
| Native OS cursor plane (`0x09`) | `385 ms` cross-ocean RTT | Instant local pointer tracking, zero cursor lag |
| `dlopen("libopus")` stereo audio (`0x04`) | 48 kHz desktop audio | **`1.536 Mbps`** PCM -> **`96 kbps`** Opus (`16x` smaller) |

<details>
<summary><strong>Why H.264 High 4:4:4 instead of AV1 or 4:2:0 hardware encoders?</strong> (Chrome WebCodecs encoder shootout)</summary>

We benchmarked Pulse's `libx264` High `4:4:4` (`pulse-fast`) head to head against `aomenc` AV1-SCC `4:4:4`, `SVT-AV1` v4.2.0, and Apple `h264_videotoolbox` / `hevc_videotoolbox` at `1280x720@60` in real Chrome WebCodecs:

- **The `4:2:0` ceiling:** Even at infinite bitrate, `4:2:0` subsampling caps red/green chroma sharpness at `29.2 dB` V-PSNR (`0.929` SSIM) on 1px syntax-highlighted code. Pulse `4:4:4` clears `37.85 to 41.65 dB` (`0.976 to 0.987` SSIM) in real time.
- **`aomenc` AV1-SCC `4:4:4`:** Cuts code-scroll bitrate (`1.17 Mbps` vs `1.88 Mbps`), but encodes **`3.2x to 5.2x` slower** (`4.7 to 9.8 ms/f` vs `1.48 to 1.87 ms/f`), triggers **`92 to 194 ms` keyframe stalls** (6 to 12 dropped frames on join), and fails 60 fps on 4-vCPU cloud VMs.
- **`SVT-AV1` v4.2.0:** Rejects `4:4:4` outright (`4:2:0` only, `29.0 dB` smeared text) and disables screen-content tools in realtime mode (`p12`), inflating code-scroll bitrate to `3.74 Mbps` (`2x` larger than Pulse `4:4:4`).
- **Apple `h264/hevc_videotoolbox` (`4:2:0`):** Fast (`2.1 to 2.8 ms/f`), but locked to smeared `4:2:0` chroma (`28.8 dB`). On Apple Silicon, Pulse uses VideoToolbox **HEVC `4:4:4`** directly instead.

Full tables, PSNR/SSIM breakdowns, and methodology: [docs/av1-scc-bench.md](docs/av1-scc-bench.md).

</details>

## Quick start

Build `./bin/pulse` for your current OS (Apple Silicon VideoToolbox host on macOS, X11 plus `libx264`/NVENC/VAAPI host on Linux) and start serving:

```bash
make build
./bin/pulse doctor
./bin/pulse serve
```

Open the printed URL in Chrome or any WebCodecs-capable browser. The binary embeds its own viewer UI, HTTP/3 WebTransport server, WebSocket fallback, and 12.36 KiB Cauchy FEC WASM core.

### Headless Linux cloud sandbox (Docker)

Run a full Xvfb desktop with openbox, xterm, `libopus` 96 kbps stereo audio, `xsel` clipboard sync, adaptive Blood Cauchy FEC, and a 0 ms hardware cursor plane in one container:

```bash
make docker
docker run --rm \
  -p 8080:8080/tcp \
  -p 8443:8443/udp \
  -e PULSE_GEOMETRY=1280x720 \
  pulse-sandbox:latest
```

Open `http://localhost:8080`. Port `8080/tcp` serves the embedded viewer and WebSocket fallback. Port `8443/udp` serves HTTP/3 WebTransport QUIC with adaptive Cauchy FEC shards.

## Embedding Pulse

Both the Linux and macOS servers embed the exact same canonical browser SDK from `web/`. You can wire Pulse into your app in three ways.

### 1. Standalone viewer

Run `./bin/pulse serve --token <secret>` and open `http://<host>:8080/?token=<secret>`. The server sets an `HttpOnly` session cookie (`SameSite=None; Secure` automatically behind an HTTPS reverse proxy) and forwards `?token=` across worker, worklet, clipboard, and `/wt-cert-hash` requests.

### 2. One-line iframe

```html
<iframe
  src="https://your-sandbox-host:8080/?token=SECRET"
  allow="clipboard-read; clipboard-write; autoplay"
  style="width: 100%; height: 600px; border: 0;"
></iframe>
```

### 3. `<pulse-viewer>` Web Component or JavaScript SDK

Load the Web Component directly from a running Pulse server or bundle `web/` (`@zingzy/pulse-client`) into your frontend:

```html
<script type="module" src="https://your-host:8080/pulse-viewer.js"></script>

<pulse-viewer
  ws-url="wss://your-host:8080/ws"
  wt-url="https://your-host:8443/wt"
  wt-cert-hash-url="https://your-host:8080/wt-cert-hash"
  token="SECRET"
  muted
></pulse-viewer>
```

For full programmatic control, import `PulseVideoClient` from `web/pulse-video-client.js`:

```js
import { PulseVideoClient } from "./web/pulse-video-client.js";

const client = new PulseVideoClient({
  canvas: document.querySelector("#screen"),
  wsUrl: "wss://your-host:8080/ws",
  wtUrl: "https://your-host:8443/wt",
  wtCertHashUrl: "https://your-host:8080/wt-cert-hash",
  token: "SECRET",
  onState: (s) => console.log("state:", s),
  onStats: (st) => console.log("fps:", st.fps, "rtt:", st.rttMs),
});

client.connect();
```

On connect, the SDK probes `VideoDecoder.isConfigSupported()` (`prefer-hardware`, then `no-preference`, then `prefer-software`) and sends `{ t: "caps", h264_444, hevc_444 }` so browsers without `4:4:4` support (such as Safari) fall back cleanly to `4:2:0` on the server.

## Architecture

```text
+-----------------------------------+     +----------------------------------------+
| Host capture                      |     | 4:4:4 encode                           |
| Linux: MIT-SHM + XDamage +        | --> | Linux: dirty-rect J444 + ROI (-2 QP)   |
|        XFixes cursor (0x09)       |     |   libx264 High 4:4:4 + Intra-Refresh   |
|        PipeWire / NVENC / VAAPI   |     |   (auto 4:2:0 fallback on client caps) |
| macOS: ScreenCaptureKit (120 Hz)  |     | macOS: Metal 444f + VideoToolbox HEVC  |
|        Metal 444f CSC + NSCursor  |     |   4:4:4 / H.264 (SPS VUI zero-reorder) |
+-----------------------------------+     +----------------------------------------+
                                                              |
                                                              v
+-----------------------------------+     +----------------------------------------+
| Browser SDK (0 KB pixel WASM)     |     | Transport, audio, and flow control     |
| WebCodecs VideoDecoder (Worker)   | <-- | HTTP/3 WebTransport QUIC (auto /ws)    |
| OffscreenCanvas + main fallback   |     | Gilbert-Elliott adaptive Blood Cauchy  |
| AudioWorklet 48->44.1 kHz Opus    |     |   FEC (12.36 KiB WASM) + ACK metering  |
| 0 ms native OS cursor plane       |     | Zero-dep dlopen libopus 96 kbps stereo |
+-----------------------------------+     +----------------------------------------+
```

## Current scope and limitations

- **Linux host (`server/linux`)**: verified end to end on X11/Xvfb with `libx264` High `4:4:4` (and dynamic `4:2:0` fallback), `MIT-SHM`, `XDamage`, `XFixes`, `XTest`, `libopus`, and `xclip`/`xsel`. The NVIDIA NVENC, VAAPI DMA-BUF, and PipeWire backends in `server/linux-gpu` load dynamically via `dlopen` and pass unit tests, though they have not yet been bench-verified on a physical NVIDIA or AMD Linux GPU.
- **macOS host (`server/macos`)**: verified end to end on Apple Silicon with ScreenCaptureKit, Metal `444f` CSC, VideoToolbox HEVC `4:4:4`, `NSCursor`, `NSPasteboard`, and `dlopen("libopus")`. Remote input defaults to `--allow-input=false` until explicitly enabled.
- **Windows host**: not implemented yet (`capture_windows_stub.go` is a placeholder for future DXGI Desktop Duplication work).
- **Opt-in experimental perception features**: client-side scroll timewarp and local keystroke echo stay disabled by default (`scrollTimewarp: false`, `localEcho: false`) so real web pages never experience visual distortion out of the box.

## Repository layout

```text
server/
  linux/       Linux X11 + libx264 High 4:4:4 server, QUIC WebTransport, adaptive FEC, Opus audio
  linux-gpu/   Linux NVENC 4:4:4, VAAPI DMA-BUF, and Wayland PipeWire runtime-loaded backends
  macos/       macOS Apple Silicon ScreenCaptureKit + Metal 444f + VideoToolbox HEVC 4:4:4 server
web/           Canonical zero-dependency browser SDK (<pulse-viewer>, Worker, AudioWorklet, tests)
fec/           Freestanding Blood Cauchy GF(2^8) MDS FEC source compiled to 12.36 KiB WASM
docker/        Headless Xvfb + openbox + Pulse sandbox container entrypoint
docs/
  av1-scc-bench.md  Empirical AV1-SCC 4:4:4 vs libx264 High 4:4:4 Chrome WebCodecs shootout
```

## Build targets

```bash
make build          # Auto-detect macOS or Linux and build ./bin/pulse
make build-macos    # Build server/macos -> ./bin/pulse
make build-linux    # Build server/linux (CGo + libx264/X11/XFixes) -> ./bin/pulse
make sync-sdk       # Sync canonical web/ files into Linux and macOS embedded webui/
make check-sdk-sync # Fail if embedded webui/ drifts from web/
make test           # Run Go race tests, Web SDK tests, and SDK sync check
make docker         # Build pulse-sandbox:latest from Dockerfile
make clean          # Remove ./bin
```

## Further reading

- Full codec shootout: [AV1 4:4:4 Screen Content Coding vs `libx264` High 4:4:4 in Chrome WebCodecs](docs/av1-scc-bench.md).

## License

MIT. See [LICENSE](LICENSE).
