# `sdr-voter`

> **⚠️ Early Development Notice (Alpha / Beta):** `sdr-voter` is currently in early active development and intended for **testing and experimentation only**. Features, configuration defaults, and behavior may change between builds, and performance may vary depending on your SDR hardware, RF environment, and AllStarLink host configuration. Please test thoroughly on the bench before deploying on production repeater links.

Software-defined AllStarLink (`chan_voter`) receiver and voter platform packaged as a single portable executable for Linux (`amd64`, Raspberry Pi `arm64`/`armhf`) and **Windows (`amd64`)**.

## Core Receiver & AllStarLink Features

- **Drop-In AllStarLink Receiver & Multi-Site Voter:** Connects directly to AllStarLink `chan_voter` (ASL3 and ASL2) in General-Purpose or GPS-synchronized voting mode, with automatic backup-host failover, adjustable jitter buffer, and mixed-RTCM RSSI compatibility.
- **Simple Hardware & Low-Latency SDR Support:** Works with local USB SDRs (with automatic on-demand hardware detection and Low-Latency USB mode for fast COR/audio response), remote `rtl_tcp` servers over LAN/VPN, recorded IQ files, or the built-in test generator.
- **Hardware GPS & 1PPS Timing:** Supports USB/UART GPS receivers and Raspberry Pi GPIO 1PPS (NMEA, u-blox, and Trimble) with hardware-voter lock/holdover behavior, optional serial safety fallback, and 24-hour anomaly tracking.
- **Clean Repeater Audio & Squelch:** Eliminates squelch-tail noise bursts, drops COR immediately on clean strong-signal unkeys, rejects idle noise and CTCSS tones cleanly, and holds RSSI steady during loud speech peaks.

## Above-and-Beyond SDR Features

- **Live RF Spectrum & Waterfall in Your Browser:** Watch real-time RF activity around your channel with adjustable noise floor, vertical zoom (sliders or mouse scroll wheel), selectable sweep speed (`2–25 fps`), and a draggable spectrum/waterfall divider. Safe to share as a read-only public status page — controls, passwords, version, and host OS stay hidden from visitors.
- **Live Audio Deviation Meter & On-the-Fly Adjustments:** Calibrated 0–5 kHz AllStarLink audio meter lets you dial in audio gain and voter buffer live while listening — without restarting the receiver or dropping the voter link.
- **Built-In On-Air DTMF Audio Check & Voice Parrot (`*55`):** Operators dial `*55` and talk; `sdr-voter` measures their live voice level, speaks back a plain-English verdict (*very low, low, pretty good, normal, a little high,* or *way too hot*) using built-in voice prompts, and echoes back their clean voice with DTMF tones automatically trimmed — zero extra software needed.
- **Offline 21,000+ Repeater Finder & Quick Presets:** Search repeaters by callsign, AllStar Node #, city, state, band, frequency, or PL tone, tune input or output in one click, and save favorites as persistent presets.
- **Remote Audio Monitor & Diagnostic Recording:** Listen live in your browser, auto-record transmissions as WAV files, capture raw RF IQ recordings for interference analysis, replay clips over the repeater, and export diagnostic bundles or `.toml` configs in one click.
- **Experimental Digital-Mode Interference Gate:** Spots DMR, P25, YSF, and D-STAR falsely opening an analog repeater with zero added audio latency — run in **Log Only** mode to pinpoint interference timestamps in the Audit Log, or **Block & Log** to keep digital hash off your repeater.
- **Built-In Security, GeoIP/ISP Audit Logs & Multi-Platform Alerts:** Multi-user web login (`admin` / `operator`), automatic blocking of brute-force attempts and vulnerability scanners, Country & ISP labels on every logged IP, and instant alerts + scheduled health digests sent to **Email, Discord, Slack, ntfy, Pushover, or Custom Webhooks** (covering new/changed accounts, blocked attacks, GPS lock issues, digital RF interference, and voter/SDR faults).
- **4 Console Themes & Built-In Operator Manual:** Choose from Midnight SDR, Green Phosphor, Amber Monochrome, or Daylight Clean, with a full operator guide built right into the web console.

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
make package VERSION=v0.4.1
```

## Credits, Data Licenses & Acknowledgments

`sdr-voter` is an independent, clean-room Go implementation built on the shoulders of the open-source amateur radio and SDR community. `sdr-voter` is **not affiliated with, sponsored by, or endorsed by AllStarLink, Inc., Osmocom, RTL-SDR Blog, or HearHam**.

Sincere thanks and credit to the developers, projects, and open data providers whose protocols, drivers, and directories made this project possible:

- **AllStarLink & `app_rpt` Developers (originally created by Jim Dixon, WB6NIL — SK):**
  `sdr-voter` implements the open AllStarLink `chan_voter` / RTCM network voter protocol (authentication, General-Purpose and GPS voting modes, RSSI/audio streaming, and timing).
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
- **SVOX Pico TTS (`libttspico`):**
  Embedded 8 kHz G.711 µ-law voice prompts for the zero-dependency DTMF Audio Check (`internal/audio/prompts/*.ulaw`) were pre-rendered using open-source SVOX Pico (Apache License 2.0).
- **The Go Project:**
  For the Go language and standard library enabling portable single-binary builds across Linux, Raspberry Pi, and Windows ([go.dev](https://go.dev/)).

## License

- **Source Code:** Licensed under the **GNU General Public License v3.0 (GPL-3.0)** — see [LICENSE](LICENSE) for full terms.
- **Bundled Repeater Directory (`internal/web/static/repeaters.json.gz`):** Portions derived from AllStarLink public directories are shared under **CC BY-SA 4.0** ([creativecommons.org/licenses/by-sa/4.0](https://creativecommons.org/licenses/by-sa/4.0/)); HearHam repeater entries are included with attribution per [hearham.com/repeaters](https://hearham.com/repeaters).
