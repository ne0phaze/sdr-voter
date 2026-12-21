# AGENTS.md — `sdr-voter`

Project guide and living status tracker for coding agents working in `/home/agy/sdr-voter`.
Keep this file updated whenever architecture, build/deploy targets, invariants, or major in-progress work changes.

---

## 1. Project Overview

**`sdr-voter`** is a zero-CGO (`CGO_ENABLED=0`), zero-external-dependency Go 1.22 software-defined AllStarLink (`chan_voter`) receiver, DSP demodulator, GPS/1PPS voter client, and hardened real-time Web UI packaged as a single portable binary for Linux (`amd64`, `arm64`, `armhf`) and Windows (`amd64`).

### Core Constraints
- **Pure Go / stdlib only:** `go.mod` has zero third-party Go dependencies; keep `CGO_ENABLED=0` cross-compilation working out of the box for all targets.
- **No external runtime required for core operation:** Local RTL-SDR uses `rtl_sdr` (low-latency USB pipe on Linux/macOS) or loopback `rtl_tcp` (Windows + live gain/calibration/Smart Auto). Embedded web assets (`internal/web/static/*`) and embedded voice prompts (`internal/audio/prompts/*`) are compiled into the binary via `go:embed`.
- **ARM / Raspberry Pi CPU budget:** Keep hot 20 ms DSP loops zero-allocation and lightweight (`fastAtan2`, double-buffered FIR decimators, preallocated scratch buffers).

---

## 2. Repository Map

| Path | Purpose |
| --- | --- |
| `cmd/sdr-voter/main.go` | CLI entrypoint, flags, config loading, headless & `--web` startup |
| `internal/config/` | TOML load/save/parse, defaults, `ResetTuningDefaults`, validation |
| `internal/sdr/` | Input backends (`rtlsdr`, `rtl_tcp`, `file`, `synth`), on-demand USB detection, R820T gain steps, offset tuning |
| `internal/dsp/` | 48 kHz IF decimation, FM discriminator, 128-bin FFT spectrum, 6th-order Butterworth HPF/de-emphasis, CTCSS Goertzel, dual-timescale squelch + BEW RSSI, STE 80 ms lookahead, voice AGC, experimental DMR/4FSK digital gate, DTMF detector, audio level grader |
| `internal/audio/` | 8 kHz PCM16 / G.711 µ-law sinks, embedded prompt packs (`us_female`, `uk_female` × `proper`/`polite`/`snarky`/`sarcastic`), pluggable TTS synthesis (`tts.go`), optional managed TTS installer (`installer.go`) |
| `internal/engine/` | Receiver loop orchestration, `SmartGainController` (`gain.go`), idle/live RF calibration, DTMF Audio Check & Voice Parrot (`parrot.go`), WAV/IQ capture, diagnostic JSON export |
| `internal/voter/` | AllStarLink `chan_voter` / RTCM UDP protocol, CHAP auth, General-Purpose & GPS voting, host flags, failover, DSCP, TX jitter buffer |
| `internal/gps/` | Serial NMEA/UBX/TSIP parser, Linux `/dev/pps0` 1PPS, RTCM lock/holdover state machine & 24h anomaly tracking |
| `internal/timing/` | Monotonic/wall/GPS timestamp provider for 20 ms frames |
| `internal/telemetry/` | Lock-safe real-time `Snapshot` hub + ring buffer for SSE and diagnostics |
| `internal/notify/` | SMTP email alerts/digests + Discord/Slack/ntfy/Pushover/Generic JSON webhooks |
| `internal/web/` | Embedded single-file Web Console (`static/index.html`), auth/RBAC/audit/auto-ban (`security.go`), GeoIP/ISP lookup (`geoip.go`), bundled offline repeater directory (`repeaters.go`, `static/repeaters.json.gz`), presets (`presets.go`) |
| `configs/` | `sdr-voter.example.toml` |
| `packaging/` | `sdr-voter.service` systemd unit |
| `scripts/` | `install.sh`, `uninstall.sh`, `install.ps1`, `uninstall.ps1` |

---

## 3. Key Architecture & Invariants

- **Sample Rates & DSP Pipeline (`internal/dsp/pipeline.go`):**
  - `sdr.sample_rate_hz` must be a positive multiple of `48000` (default `240000`, options include `240000`, `288000`, `960000`, `1056000`, `1920000`).
  - Decimates IQ to `48000 Hz` intermediate rate (960 samples / 20 ms frame), demodulates FM, decimates audio to `8000 Hz` (160 samples / 20 ms frame) PCM16 + µ-law.
  - **DSP Channel Filter Bandwidth (`dsp.channel_bw_hz`):** Validated `[4000, 40000]` Hz (default `12500.0`). In the Web UI and `/api/start`, custom selection is **only unlocked when `sdr.sample_rate_hz > 240000`**; at `<= 240000 Hz` it stays locked to `12500 Hz`. Active `channel_bw_hz` is published in telemetry and rendered as the shaded passband on the live spectrum.
- **Smart Auto RF Gain (`internal/engine/gain.go`):**
  - Regulates idle `WidebandDBFS` into the `-20.0` to `-14.0 dBFS` sweet spot (avoiding blind climbs to `40.2 dB`).
  - Fast anti-clip drops 2 steps on severe clip (`>= 5%` clip or carrier `> -0.5 dBFS`, 350 ms cooldown) and 1 step on sustained mild overload (`>= 0.5%` clip, wideband `> -6.0 dBFS`, or carrier `> -1.5 dBFS`, 3 frames, 650 ms cooldown).
  - Sustained idle wideband `> -14.0 dBFS` (1.2 s) trims down 1 step.
  - Every step-up arms a post-step verification probe (`900 ms` USB/`rtl_tcp` settle + `400 ms` eval) and **reverts to the prior step** + sets a 60 s soft ceiling (early release if wideband drops `>= 3 dB`) if wideband exceeds `-15.5 dBFS`, clipping appears (`>= 0.05%`), or wideband/channel noise jumps non-linearly (IMD/desense).
  - Strictly clamps `currentGainDB <= maxGainDB` in `smart_auto` mode.
- **DTMF Audio Check & Voice Parrot (`internal/engine/parrot.go`, `internal/dsp/dtmf.go`, `internal/audio/`):**
  - Overlapped 10 ms Hann-windowed Goertzel DTMF detector with optional internal 750 µs FM de-emphasis (`SetFlatInput`) so flat discriminator audio decodes pre-emphasized HT DTMF cleanly.
  - Supports 4 built-in personality presets (`proper`, `polite`, `snarky`, `sarcastic`) across `us_female` and `uk_female` embedded µ-law packs, custom admin phrases, and pluggable TTS engines (`auto`, `builtin`, `pico2wave`, `espeak-ng`, `espeak`, `flite`, `piper`, `sapi`, `say`) via `/api/parrot/voices`, `/api/parrot/config`, and `/api/admin/parrot/install-engine`.
- **Web UI & Security (`internal/web/`):**
  - Public endpoints (`/api/public/state`, `/api/public/events`) must NEVER expose version, OS, arch, credentials, or control endpoints.
  - All config changes should be reflected in `DiffConfigs` (`internal/web/security.go`) so the Audit Log stays accurate.
  - `internal/web/static/index.html` is a single embedded HTML/CSS/JS file; verify JS syntax with `node --check` after editing.

---

## 4. Build, Test & Deployment Commands

```bash
# Build native binary -> bin/sdr-voter
make build

# Run tests (see known GPS date note below)
go test ./...
make test          # go test -race -v ./...
make vet

# Cross-compile all targets -> dist/
make cross-all

# Build full release archives -> dist/release/
make package VERSION=v0.4.2

# Validate inline JS syntax in index.html
python3 -c "import re, pathlib, subprocess; html = pathlib.Path('internal/web/static/index.html').read_text(); js = re.search(r'<script>([\s\S]*?)</script>', html).group(1); p = subprocess.run(['node', '--check'], input=js, text=True, capture_output=True); print('JS syntax OK' if p.returncode == 0 else p.stderr); exit(p.returncode)"
```

### NAS / SAN Staging Location
- **Path:** `/mnt/NAS-Code-Projects/sdr-voter/` (host NFS/NAS mount outside the default sandbox).
- Holds release `.tar.gz` / `.zip` archives (`sdr-voter-vX.Y.Z-linux-{amd64,arm64,armhf}.tar.gz`, `windows-amd64.zip`), `install.sh`, `install.ps1`, `uninstall.sh`, `uninstall.ps1`, `SHA256SUMS`, and field captures.
- Always build/package inside the workspace first, then copy finalized artifacts to `/mnt/NAS-Code-Projects/sdr-voter/`.

### Known Quirks
- `internal/gps` `TestRTCMLockStateMachineHoldoverStrictUnlockAnd24hEscalation` uses a hardcoded `2026-12-03` timestamp while pruning anomalies against `time.Now()`, causing a false test failure on dates after `2026-12-04`. All other packages pass cleanly.

---

## 5. Git & Release Conventions

- Always sign off commits (`git commit -s`) and include the `Co-Authored-By` trailer per user rules.
- Keep GitHub release titles to the tag name only (e.g. `v0.4.2`) with concise structured release notes (`Build` / `Boards` or platforms, `What's Included in Release Assets`, `Highlights`, `Contributors`).

---

## 6. Current Workspace Status (Unreleased Changes Since `v0.4.1`)

`HEAD` is at `4538d81` (`v0.4.1`). The working tree currently contains uncommitted work for the next release (`v0.4.2` candidate):
1. **Conditional DSP Channel Filter Bandwidth (`dsp.channel_bw_hz`):** Exposed `#channelBW` selector in Web UI (enabled only when `sample_rate_hz > 240000`), enforced in `/api/start`, published in telemetry for live spectrum passband shading, logged in `DiffConfigs`, covered by tests.
2. **Smart Auto RF Gain Overhaul (`internal/engine/gain.go`):** Wideband IQ sweet-spot regulation (`-20` to `-14 dBFS`), post-step probe verification with automatic rollback + 60 s soft ceiling, idle high-wideband trim-down, and strict `maxGainDB` clamping.
3. **Enhanced DTMF, Level Grader & Voice Parrot (`internal/audio/`, `internal/dsp/dtmf.go`, `internal/dsp/level_grader.go`, `internal/engine/parrot.go`, `internal/web/`):**
   - Overlapped 10 ms Hann DTMF detection with flat-discriminator 750 µs de-emphasis compensation.
   - Expanded embedded prompt packs (`us_female`, `uk_female` × `proper`/`polite`/`snarky`/`sarcastic`), custom admin phrases, pluggable TTS engine support + managed TTS installer, and live Parrot config/preview API endpoints.
   - Live squelch threshold hot-update (`UpdateThresholds`), audio AGC default boost `12.0 dB`, and diagnostic JSON export with recent audit entries.
4. **Reliability Hardening, Watchdog Failover & Login Hygiene:**
   - **CHAP Re-Auth Fix (`internal/voter/client.go`):** No longer treats `Payload Type 0, flags=0` (initial challenge or host disconnect/reject re-challenge) as `authenticated=true`; immediately drops stale auth and re-sends digest on re-challenge even when `hostChallenge` is unchanged; lowered keepalive interval to `1.0 s`.
   - **Monotonic Timing Fix (`internal/voter/client.go`, `internal/engine/engine.go`, `internal/engine/parrot.go`):** Stopped stripping Go's monotonic clock via `.UTC()` on internal elapsed-time comparisons (`lastRX`, `lastKeepalive`, `lastPingReply`, parrot timers, gain timers) so backwards NTP/RTC clock jumps can never freeze keepalives or timeout detection.
   - **Live SDR Auto-Reconnect & Journald Logging (`internal/engine/engine.go`, `packaging/sdr-voter.service`):** Live `rtlsdr`/`rtl_tcp` read errors drop COR cleanly and auto-reconnect with bounded backoff (`2–10 s`) instead of exiting `runLoop` permanently; health faults and voter auth transitions now log to `journald`; added `time-sync.target` to `sdr-voter.service`.
   - **Digital Gate PL Guard (`internal/dsp/digital_gate.go`):** Protects weak/moderate PL-matched analog stations (`>= 8 dB` CTCSS SNR, `>= 6 dB` quieting) from false `4FSK/Digital` gating.
   - **AllStarLink Failover Watchdog & UI Receiver Switch (`packaging/watchdog/`, `internal/config/config.go`, `internal/voter/client.go`, `internal/engine/engine.go`, `internal/web/`):** Standalone `sdr-voter-watchdog.service` for AllStarLink hosts monitoring `sdr-voter` via `/api/public/state` + `asterisk -rx "voter ping <client> 1"`, failing over to a backup hardware RTCM after 3 failed checks (~15 s), auto-failing back after 5 min continuous health when idle, with Discord alerts and exact offline downtime tracking/reporting (`journald` + Discord embeds + Web UI downtime readout). Includes a Bearer-API-key + IP-allowlisted HTTP control API (`:8889`, `/api/watchdog/status`, `/api/watchdog/switch`, `/api/watchdog/config`) with persisted `override` (`auto` / `manual_backup`), `auto_failback` admin toggle, and outage/downtime state, paired to `sdr-voter` (`voter.watchdog_url` + write-only `voter.watchdog_api_key`) and exposed via `/api/voter/watchdog*` (including admin-only `/api/voter/watchdog/policy`) with live SDR ↔ RTCM switching in both Tab 1 (authenticated operators only) and Tab 2 Section 3. Whenever the hardware RTCM (`backup`) is active (via UI switch or automatic failover), `sdr-voter` pauses CHAP auth & UDP TX (`SetPaused(true)`, showing `VOTER STANDBY`) and automatically resumes authentication when switched back to `primary`.
   - **Login UI Hygiene (`internal/web/static/index.html`):** Removed the `"admin"` username placeholder suggestion from `#loginUser` in the login modal.
5. **Release Packaging:** Run `make package VERSION=v0.4.2` to produce multi-arch release archives.
