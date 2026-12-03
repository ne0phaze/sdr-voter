# `sdr-voter`

> **⚠️ Early Development Notice (Alpha / Beta):** `sdr-voter` is currently in early active development and intended for **testing and experimentation only**. Features, configuration defaults, and behavior may change between builds, and performance may vary depending on your SDR hardware, RF environment, and AllStarLink host configuration. Please test thoroughly on the bench before deploying on production repeater links.

Software-defined AllStarLink (`chan_voter`) receiver and voter platform written in pure Go (`CGO_ENABLED=0`, `-trimpath`) for portable single-binary deployment across Linux (`amd64`, `arm64`, `armhf`) and **Windows (`amd64`)**.

## Key Features

- **Responsive Web Console with Public Waterfall & Password-Protected Admin Portal:**
  - **Public Read-Only View:** Live VOTER RSSI (`0–255`), ASL-calibrated Audio Deviation Meter (`0–5 kHz`), Carrier Power, FM Noise Quieting, CTCSS/PL detection, sparkline, and **128-bin real-time SDR RF Spectrum & Scrolling Waterfall** with adjustable noise floor, vertical scale (sliders & scroll wheel), sweep rate (`2–25 fps`), and draggable spectrum/waterfall layout split — safe to expose publicly with zero access to settings, credentials, software version, or host OS/architecture.
  - **Password-Protected Operator & Admin Console:** Salted PBKDF2-HMAC-SHA256 multi-user accounts (`admin` / `operator`), `HttpOnly`/`SameSite=Strict` sessions, trusted reverse proxy / Cloudflare real-IP extraction, **automatic IP blocking** against automated login rate abuse, credential brute-force attacks, 404 directory enumeration, excessive request rates, and vulnerability scanners, a **persistent Audit Log** with configurable disk retention, exact configuration diffs, and automatic **Country & ISP** IP labeling, plus **Multi-Platform Alerts & Scheduled Health Digests** (SMTP Email + **Discord, Slack, ntfy, Pushover, and Generic JSON Webhooks**) covering account changes, automated login/intrusion blocks, GPS lock & 24h repeated anomaly escalations, digital RF interference bursts, and voter/SDR health faults.
  - **4 Color Schemes** (Midnight SDR, Green Phosphor, Amber Monochrome, Daylight Clean) and a built-in **Operator Manual** inside the protected console.
  - **Offline 21,000+ Repeater Directory & Custom Presets:** Search AllStarLink + HearHam repeaters by callsign, AllStar Node #, city, state, band, frequency, or PL tone, and save any repeater as a persistent **Quick Preset** (`Voter RX Input` or `Monitor Output`).
  - **Automatic Config Persistence & Diagnostics:** Auto-saves `sdr-voter.toml`, supports one-click TOML Import/Export, live audio gain & RTCM buffer tuning, browser audio monitor, WAV & raw `.cu8` IQ capture, Auto-Record, Send Over Repeater, Auto-Parrot test mode, and Diagnostic JSON bundles.
- **AllStarLink `chan_voter` UDP RX Client & Hardware GPS/1PPS Voting:**
  - CHAP CRC-32 authentication handshake, General-Purpose mode (`0x0020`) and **GPS-disciplined Multi-Site Voting mode**, Host Option Flag following (`FlatAudio`, `NoSubAudibleHPF`, `SendAudioAlways`), alternate failover host, UDP QoS DSCP (`CS6` default), RTCM-style TX buffer (`0–6400` samples @ 8 kHz), live GPS or static site coordinates, NAT keep-alives, 20 ms TX frame pacing, and guaranteed closing `RSSI=0` COR drop on unkey/stop/error.
  - **Hardware GPS & 1PPS Support:** Zero-CGO USB/UART serial (`/dev/ttyACM*`, `/dev/ttyUSB*`, Raspberry Pi GPIO UART `/dev/serial0`, Windows `COM*`) and Linux kernel 1PPS (`/dev/pps0` via `pps-gpio` or serial DCD) supporting **NMEA 0183**, **u-blox UBX**, and **Trimble TSIP** with strict RTCM lock/holdover gating, optional serial-UTC safety fallback, GPS/DSP timing offset calibration, and rolling 24-hour anomaly escalation.
- **Pluggable SDR Backends & NBFM DSP:**
  - `rtlsdr` (local SDR hardware with on-demand device discovery and **Low-Latency USB** `rtl_sdr -b 16KB` streaming, ~28–34 ms @ 240–288 kSPS, plus loopback `rtl_tcp` mode), `rtl_tcp`, `file` (`.cu8`/`.cf32`), and `synth`.
  - Automatic **`+53 kHz` hardware IF offset tuning** + digital NCO down-conversion (eliminates 0 Hz DC/LO spikes and ADC clipping distortion products), multi-stage FIR decimation, 6th-order out-of-band noise detector, **80 ms Squelch-Tail Eliminator (STE)**, Fast Unkey, BEW RSSI Hold, `linear_db` / `rtcm_compat` voting curves, 50-tone CTCSS Goertzel detector + voice notch, 300 Hz HPF, optional matched pole-zero 750 µs de-emphasis, ASL-calibrated FM Deviation Meter, experimental **Zero-Latency Digital-Mode Interference Gate** (DMR TDMA & 4FSK/P25/YSF/D-STAR rejection + audit logging), and experimental Voice Audio AGC.

## Installation (Linux & Windows)

Each GitHub Release includes prebuilt binary archives for `linux-amd64`, `linux-arm64`, `linux-armhf` (`.tar.gz`), and `windows-amd64` (`.zip`) — each bundling the interactive installer/uninstaller scripts (`install.sh` / `uninstall.sh` or `install.ps1` / `uninstall.ps1`) — plus GitHub's source code archives.

### Linux (Debian / Ubuntu / Mint / Raspberry Pi OS)

`install.sh` checks dependencies (including conflicting `dvb_usb_rtl28xxu` kernel drivers), installs `rtl-sdr`, installs `/usr/local/bin/sdr-voter`, `/etc/sdr-voter/sdr-voter.toml`, and `sdr-voter.service`, and guides you through an interactive initial setup:

```bash
# From an extracted release archive:
sudo ./install.sh

# Optional flags:
#   --check-deps      Audit system & RTL-SDR dependencies only
#   --configure       Re-run interactive configuration prompts
#   --non-interactive Skip prompts for automated deploys
#   --enable-service  Enable and start sdr-voter.service without prompting
#   --dry-run         Preview actions without modifying files
```

### Windows (PowerShell, no Admin required)

```powershell
powershell -ExecutionPolicy Bypass -File .\install.ps1
```

> For local USB RTL-SDR dongles on Windows, `install.ps1` offers to download the official x64 RTL-SDR utilities (`rtl_tcp.exe`, `rtlsdr.dll`) directly from [rtlsdrblog/rtl-sdr-blog](https://github.com/rtlsdrblog/rtl-sdr-blog/releases) (with SHA-256 verification; RTL-SDR V3/V4 ready; install the WinUSB driver via [Zadig](https://zadig.akeo.ie/)).

### Clean Uninstall

```bash
# Linux (pass --all to also remove /etc/sdr-voter and installed apt packages):
sudo sdr-voter-uninstall [--all]
```

```powershell
# Windows:
powershell -ExecutionPolicy Bypass -File "$env:LOCALAPPDATA\sdr-voter\uninstall.ps1" -All
```

## Quick Usage Examples

```bash
# Launch real-time Web GUI (auto-opens browser on desktop)
sdr-voter --web

# Launch Web GUI accessible over LAN/VPN (create initial Admin account via browser)
sdr-voter --web --web-listen 0.0.0.0:8080 --no-browser

# Synthetic keyed NBFM + 100.0 Hz PL bench test (CLI mode)
sdr-voter --backend synth --freq 146520000 --ctcss 100.0 --synth-ctcss 100.0 --duration 10s

# Connect to a remote rtl_tcp server and stream to AllStarLink chan_voter
sdr-voter --backend rtl_tcp --rtl-tcp 192.0.2.50:1234 --freq 146340000 --ctcss 100.0 \
  --voter-enable --voter-host 198.51.100.10 --voter-port 1667 --voter-pass myclientpass
```

## Alert Platform Setup (Discord, Slack, ntfy, Pushover & Generic Webhooks)

In **Admin Tab → Alerts, Webhooks & Scheduled Health Reports**, you can enable SMTP Email, a Webhook platform, or both:

- **Discord:** In Discord, open **Channel Settings → Integrations → Webhooks → New Webhook → Copy Webhook URL** (`https://discord.com/api/webhooks/...`). Paste into **Webhook URL**, keep **Platform = Auto-Detect**, enable the webhook, click **Save Notification Settings**, and verify with **Send Test Webhook**.
- **Slack:** Visit [api.slack.com/apps](https://api.slack.com/apps) → **Create New App** → enable **Incoming Webhooks** → **Add New Webhook to Workspace** → copy the `https://hooks.slack.com/services/...` URL into **Webhook URL**, save, and click **Send Test Webhook**.
- **ntfy (iOS / Android / Web Push):** Subscribe to a private topic in the ntfy app (e.g., `https://ntfy.sh/my-repeater-alerts-9f3a`) or your self-hosted ntfy server, paste the topic URL into **Webhook URL**, optionally add a Bearer token in **Auth / App Token**, save, and test.
- **Pushover:** Create an application at [pushover.net/apps/build](https://pushover.net/apps/build) to get an **App API Token**, set **Platform = Pushover**, **Webhook URL = `https://api.pushover.net/1/messages.json`**, **Auth / App Token** = App API Token, and **Pushover User Key** = your Pushover User Key.
- **Generic JSON (Home Assistant / Node-RED / Custom):** Set **Platform = Generic JSON** and enter your endpoint URL (+ optional Bearer token). `sdr-voter` posts JSON with fields `app`, `host`, `event`, `severity`, `title`, `message`, and `timestamp`.

## Building from Source

```bash
make build
make test
make cross-all
make package VERSION=v0.4.0
```

## Credits, Data Licenses & Acknowledgments

`sdr-voter` is an independent, clean-room Go implementation built on the shoulders of the open-source amateur radio and SDR community. `sdr-voter` is **not affiliated with, sponsored by, or endorsed by AllStarLink, Inc., Osmocom, RTL-SDR Blog, or HearHam**.

Sincere thanks and credit to the developers, projects, and open data providers whose protocols, drivers, and directories made this project possible:

- **AllStarLink & `app_rpt` Developers (originally created by Jim Dixon, WB6NIL — SK):**
  `sdr-voter`'s UDP voter client implements the open AllStarLink `chan_voter` / RTCM wire protocol (CHAP CRC-32 authentication, General-Purpose mode, RSSI/G.711 µ-law frames, and timing).
  - Project: [AllStarLink / app_rpt](https://github.com/AllStarLink/app_rpt) • [allstarlink.org](https://www.allstarlink.org/)
  - *Trademark notice:* "AllStarLink" is a trademark of AllStarLink, Inc., used here solely to accurately describe protocol compatibility.
- **Osmocom `rtl-sdr` Project (Steve Markgraf, Dimitri Stolnikov, Hoernchen & contributors):**
  For pioneering open-source RTL2832U SDR drivers and the `rtl_tcp` network IQ streaming protocol used by `sdr-voter`'s local and remote SDR backends.
  - Project: [osmocom/rtl-sdr](https://github.com/osmocom/rtl-sdr) • [osmocom.org/projects/rtl-sdr](https://osmocom.org/projects/rtl-sdr)
- **RTL-SDR Blog (`rtlsdrblog/rtl-sdr-blog`):**
  For maintaining the RTL-SDR V3/V4 driver fork (GPL-2.0). On Windows, `install.ps1` downloads the official upstream release directly from [rtlsdrblog/rtl-sdr-blog](https://github.com/rtlsdrblog/rtl-sdr-blog/releases) on demand (no third-party binaries are bundled in `sdr-voter` releases).
- **Bundled Offline Repeater & Node Directory (`internal/web/static/repeaters.json.gz`):**
  - **HearHam ([hearham.com](https://hearham.com/repeaters)):** Public repeater listings retrieved via the HearHam JSON API (`/api/repeaters/v1`), which HearHam explicitly provides free to download and use in online/offline applications.
  - **AllStarLink ([allstarlink.org](https://www.allstarlink.org/terms/)):** Public AllStarLink node directory entries (`stats.allstarlink.org` / `allmondb.allstarlink.org`), adapted and normalized into the bundled offline lookup index under the [Creative Commons Attribution-ShareAlike 4.0 International License (CC BY-SA 4.0)](https://creativecommons.org/licenses/by-sa/4.0/). Changes made: filtered to active/registered RF nodes and merged with HearHam repeater metadata into a compact JSON index.
- **Zadig (Pete Batard):**
  Recommended Windows WinUSB driver installation utility for RTL-SDR USB dongles ([zadig.akeo.ie](https://zadig.akeo.ie/)).
- **The Go Project:**
  For the Go standard library enabling zero-dependency `CGO_ENABLED=0` single-binary cross-compilation ([go.dev](https://go.dev/)).

## License

- **Source Code:** Licensed under the **GNU General Public License v3.0 (GPL-3.0)** — see [LICENSE](LICENSE) for full terms.
- **Bundled Repeater Directory (`internal/web/static/repeaters.json.gz`):** Portions derived from AllStarLink public directories are shared under **CC BY-SA 4.0** ([creativecommons.org/licenses/by-sa/4.0](https://creativecommons.org/licenses/by-sa/4.0/)); HearHam repeater entries are included with attribution per [hearham.com/repeaters](https://hearham.com/repeaters).
