#!/usr/bin/env bash
set -euo pipefail

# sdr-voter installer for Debian, Ubuntu, and Raspberry Pi OS (amd64 / arm64 / armhf)
# Supports both:
#   1) Local installation from an extracted release archive (run ./install.sh)
#   2) Standalone installation by detecting the platform and downloading a GitHub Release

REPO="${SDR_VOTER_REPO:-ne0phaze/sdr-voter}"
VERSION="${SDR_VOTER_VERSION:-latest}"
PREFIX="/usr/local"
ETC_DIR="/etc/sdr-voter"
STATE_DIR="/var/lib/sdr-voter"
SYSTEMD_DIR="/etc/systemd/system"
DESTDIR=""
INSTALL_DEPS=1
INSTALL_SERVICE=1
ENABLE_SERVICE=0
INTERACTIVE="auto"
CHECK_DEPS_ONLY=0
DRY_RUN=0

usage() {
    cat <<'EOF'
Usage: install.sh [OPTIONS]

Installs sdr-voter and required Debian/Ubuntu runtime packages for your CPU architecture.
If run inside an extracted release archive, installs the bundled binary directly.
Otherwise downloads the matching release archive from GitHub.
When run in an interactive terminal, prompts for initial receiver defaults (frequency,
PL tone, Web GUI address, AllStarLink chan_voter IP/port/passwords, and starting systemd).

Options:
  --version <tag>     Release tag to download (default: latest, e.g. v0.2.8)
  --repo <owner/repo> GitHub repository (default: ne0phaze/sdr-voter)
  --prefix <dir>      Install prefix for binaries (default: /usr/local)
  --destdir <dir>     Optional staging root directory (for testing/packaging)
  --no-deps           Skip installing Debian/Ubuntu apt dependencies (rtl-sdr)
  --no-service        Skip installing the systemd service unit
  --enable-service    Enable and start sdr-voter.service without prompting
  --configure         Force interactive configuration prompts even if config exists
  --non-interactive   Skip interactive prompts and use defaults / CLI flags only
  --check-deps        Run system & RTL-SDR dependency check only and exit
  --dry-run           Print detected platform and planned actions without modifying files
  -h, --help          Show this help message

Environment:
  GITHUB_TOKEN        Personal access token (required for downloading from a private repo
                      unless the GitHub CLI 'gh' is authenticated)
EOF
}

log()  { printf '[sdr-voter-install] %s\n' "$*"; }
warn() { printf '[sdr-voter-install] WARNING: %s\n' "$*" >&2; }
die()  { printf '[sdr-voter-install] ERROR: %s\n' "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --version)         VERSION="$2"; shift 2 ;;
        --repo)            REPO="$2"; shift 2 ;;
        --prefix)          PREFIX="$2"; shift 2 ;;
        --destdir)         DESTDIR="$2"; shift 2 ;;
        --no-deps)         INSTALL_DEPS=0; shift ;;
        --no-service)      INSTALL_SERVICE=0; shift ;;
        --enable-service)  ENABLE_SERVICE=1; shift ;;
        --configure)       INTERACTIVE="yes"; shift ;;
        --non-interactive) INTERACTIVE="no"; shift ;;
        --check-deps)      CHECK_DEPS_ONLY=1; shift ;;
        --dry-run)         DRY_RUN=1; shift ;;
        -h|--help)         usage; exit 0 ;;
        *)                 die "Unknown argument: $1 (use --help)" ;;
    esac
done

detect_os() {
    if [[ ! -r /etc/os-release ]]; then
        die "Cannot detect Linux distribution (/etc/os-release not found)."
    fi
    # shellcheck disable=SC1091
    . /etc/os-release
    OS_ID="${ID:-unknown}"
    OS_LIKE="${ID_LIKE:-}"
    OS_PRETTY="${PRETTY_NAME:-$OS_ID}"

    case "$OS_ID" in
        debian|ubuntu|raspbian)
            OS_FAMILY="debian"
            ;;
        *)
            if [[ "$OS_LIKE" == *debian* || "$OS_LIKE" == *ubuntu* ]]; then
                OS_FAMILY="debian"
            else
                OS_FAMILY="other"
            fi
            ;;
    esac
}

detect_arch() {
    local machine
    machine="$(uname -m)"
    case "$machine" in
        x86_64|amd64)
            ARCH="amd64"
            ;;
        aarch64|arm64)
            ARCH="arm64"
            ;;
        armv7l|armv7*|armhf)
            ARCH="armhf"
            ;;
        armv6l)
            warn "ARMv6 detected; attempting armhf binary (ARMv7+ recommended)."
            ARCH="armhf"
            ;;
        *)
            die "Unsupported CPU architecture: $machine (supported: amd64, arm64, armhf)"
            ;;
    esac
}

require_root_if_needed() {
    if [[ -n "$DESTDIR" || "$DRY_RUN" -eq 1 ]]; then
        return 0
    fi
    if [[ "$(id -u)" -ne 0 ]]; then
        die "Please run with sudo or as root (or pass --destdir <dir> for a local staged install)."
    fi
}

install_apt_dependencies() {
    if [[ "$INSTALL_DEPS" -eq 0 ]]; then
        log "Skipping apt dependency installation (--no-deps)."
        return 0
    fi
    if [[ "$OS_FAMILY" != "debian" ]] || ! command -v apt-get >/dev/null 2>&1; then
        warn "Non-Debian/Ubuntu system detected ($OS_PRETTY); skipping automatic apt package install."
        warn "Install 'rtl-sdr' manually if you plan to use a local RTL-SDR USB dongle."
        return 0
    fi

    local wanted=(rtl-sdr ca-certificates)
    local to_install=()
    local pkg
    for pkg in "${wanted[@]}"; do
        if ! dpkg-query -W -f='${Status}' "$pkg" 2>/dev/null | grep -q "install ok installed"; then
            to_install+=("$pkg")
        fi
    done

    if [[ "${#to_install[@]}" -eq 0 ]]; then
        log "Required Debian/Ubuntu packages already installed (${wanted[*]})."
        return 0
    fi

    if [[ "$DRY_RUN" -eq 1 ]]; then
        log "[dry-run] Would install apt packages: ${to_install[*]}"
        return 0
    fi

    log "Installing required Debian/Ubuntu packages: ${to_install[*]}"
    DEBIAN_FRONTEND=noninteractive apt-get update -qq
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${to_install[@]}"

    mkdir -p "${DESTDIR}${STATE_DIR}"
    local state_file="${DESTDIR}${STATE_DIR}/installed-packages"
    touch "$state_file"
    for pkg in "${to_install[@]}"; do
        if ! grep -qx "$pkg" "$state_file"; then
            echo "$pkg" >> "$state_file"
        fi
    done
}

resolve_source_dir() {
    local script_dir
    script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

    # Case 1: Running from an extracted release archive (binary next to install.sh)
    if [[ -x "${script_dir}/sdr-voter" ]]; then
        SRC_DIR="$script_dir"
        log "Using local extracted release files in ${SRC_DIR}"
        return 0
    fi

    # Case 2: Running from a git checkout with built dist/ binary
    if [[ -x "${script_dir}/../dist/sdr-voter-linux-${ARCH}" ]]; then
        TMP_DIR="$(mktemp -d)"
        cp "${script_dir}/../dist/sdr-voter-linux-${ARCH}" "${TMP_DIR}/sdr-voter"
        cp "${script_dir}/../configs/sdr-voter.example.toml" "${TMP_DIR}/sdr-voter.example.toml"
        cp "${script_dir}/../packaging/sdr-voter.service" "${TMP_DIR}/sdr-voter.service"
        cp "${script_dir}/uninstall.sh" "${TMP_DIR}/uninstall.sh"
        SRC_DIR="$TMP_DIR"
        log "Using local repository build for linux/${ARCH}"
        return 0
    fi

    # Case 3: Standalone mode — download matching release archive from GitHub
    TMP_DIR="$(mktemp -d)"
    local asset_pattern="sdr-voter-*-linux-${ARCH}.tar.gz"
    if [[ "$VERSION" != "latest" ]]; then
        asset_pattern="sdr-voter-${VERSION}-linux-${ARCH}.tar.gz"
    fi

    if [[ "$DRY_RUN" -eq 1 ]]; then
        log "[dry-run] Would download ${asset_pattern} from github.com/${REPO} (version=${VERSION})"
        SRC_DIR=""
        return 0
    fi

    log "Downloading ${asset_pattern} from github.com/${REPO} (${VERSION})..."
    local archive_path=""
    if command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
        if [[ "$VERSION" == "latest" ]]; then
            gh release download --repo "$REPO" --pattern "$asset_pattern" --dir "$TMP_DIR"
        else
            gh release download "$VERSION" --repo "$REPO" --pattern "$asset_pattern" --dir "$TMP_DIR"
        fi
        archive_path="$(find "$TMP_DIR" -maxdepth 1 -name "sdr-voter-*-linux-${ARCH}.tar.gz" | head -n 1)"
    else
        command -v curl >/dev/null 2>&1 || die "'curl' (or authenticated 'gh') is required to download releases."
        local api_url
        if [[ "$VERSION" == "latest" ]]; then
            api_url="https://api.github.com/repos/${REPO}/releases/latest"
        else
            api_url="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
        fi
        local auth_header=()
        if [[ -n "${GITHUB_TOKEN:-}" ]]; then
            auth_header=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
        fi
        local release_json
        release_json="$(curl -fsSL -H "Accept: application/vnd.github+json" "${auth_header[@]}" "$api_url")" \
            || die "Failed to query GitHub release API (${api_url}). If the repo is private, export GITHUB_TOKEN or authenticate 'gh'."

        local asset_api_url
        asset_api_url="$(printf '%s' "$release_json" | grep -E '"url":|"name":' | paste - - \
            | grep "linux-${ARCH}\.tar\.gz" | head -n 1 | sed -E 's/.*"url": "([^"]+)".*/\1/')"
        [[ -n "$asset_api_url" ]] || die "Could not find linux-${ARCH}.tar.gz asset in release ${VERSION}."

        archive_path="${TMP_DIR}/sdr-voter-linux-${ARCH}.tar.gz"
        curl -fsSL -L -H "Accept: application/octet-stream" "${auth_header[@]}" "$asset_api_url" -o "$archive_path"
    fi

    [[ -n "$archive_path" && -f "$archive_path" ]] || die "Downloaded release archive not found."
    tar -xzf "$archive_path" -C "$TMP_DIR"
    SRC_DIR="$(dirname "$(find "$TMP_DIR" -name sdr-voter -type f | head -n 1)")"
    [[ -x "${SRC_DIR}/sdr-voter" ]] || die "Extracted archive did not contain an executable sdr-voter binary."
}

TMP_DIR=""
cleanup() {
    if [[ -n "$TMP_DIR" && -d "$TMP_DIR" ]]; then
        rm -rf "$TMP_DIR"
    fi
}
trap cleanup EXIT

check_dependencies() {
    local phase="${1:-pre}"
    local missing=0
    log "Dependency check (${phase}):"

    local cmd
    for cmd in tar awk sed install; do
        if command -v "$cmd" >/dev/null 2>&1; then
            printf '  [OK]      %-14s (%s)\n' "$cmd" "$(command -v "$cmd")"
        else
            printf '  [MISSING] %-14s (core utility required by installer)\n' "$cmd"
            missing=$((missing + 1))
        fi
    done

    if command -v curl >/dev/null 2>&1; then
        printf '  [OK]      %-14s (%s)\n' "curl" "$(command -v curl)"
    elif command -v gh >/dev/null 2>&1; then
        printf '  [OK]      %-14s (%s)\n' "gh" "$(command -v gh)"
    else
        printf '  [WARN]    %-14s (neither curl nor gh found; needed for standalone GitHub downloads)\n' "curl/gh"
    fi

    for cmd in rtl_tcp rtl_sdr rtl_test; do
        if command -v "$cmd" >/dev/null 2>&1; then
            printf '  [OK]      %-14s (%s)\n' "$cmd" "$(command -v "$cmd")"
        else
            printf '  [MISSING] %-14s (provided by apt package rtl-sdr; needed for local USB RTL-SDR)\n' "$cmd"
            missing=$((missing + 1))
        fi
    done

    if command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
        printf '  [OK]      %-14s (systemd active)\n' "systemd"
    else
        printf '  [WARN]    %-14s (systemd not active; service auto-start unavailable)\n' "systemd"
    fi

    if command -v lsmod >/dev/null 2>&1 && lsmod 2>/dev/null | grep -q '^dvb_usb_rtl28xxu'; then
        printf '  [WARN]    %-14s (kernel DVB driver dvb_usb_rtl28xxu is loaded and will claim RTL-SDR USB dongles!)\n' "dvb_driver"
        printf '            Fix: sudo modprobe -r dvb_usb_rtl28xxu  (and blacklist in /etc/modprobe.d/blacklist-rtlsdr.conf)\n'
    else
        printf '  [OK]      %-14s (conflicting DVB kernel driver not loaded)\n' "dvb_driver"
    fi

    if command -v lsusb >/dev/null 2>&1; then
        if lsusb 2>/dev/null | grep -qiE '0bda:2838|0bda:2832|RTL283'; then
            printf '  [OK]      %-14s (RTL-SDR USB dongle detected via lsusb)\n' "usb_dongle"
        else
            printf '  [INFO]    %-14s (no RTL-SDR USB dongle currently detected via lsusb)\n' "usb_dongle"
        fi
    fi

    return $missing
}

read_toml_key() {
    local file="$1"
    local section="$2"
    local key="$3"
    [[ -r "$file" ]] || return 0
    TOML_SEC="$section" TOML_KEY="$key" awk '
        BEGIN { sec = ENVIRON["TOML_SEC"]; key = ENVIRON["TOML_KEY"]; in_sec = 0 }
        /^[[:space:]]*\[[^]]+\][[:space:]]*$/ {
            line = $0
            gsub(/^[[:space:]]*\[|\][[:space:]]*$/, "", line)
            in_sec = (line == sec)
            next
        }
        in_sec && $0 ~ "^[[:space:]]*" key "[[:space:]]*=" {
            val = $0
            sub(/^[^=]*=[[:space:]]*/, "", val)
            sub(/[[:space:]]*#.*$/, "", val)
            gsub(/^[[:space:]]*"|"[[:space:]]*$/, "", val)
            print val
            exit
        }
    ' "$file"
}

toml_escape_string() {
    local s="$1"
    s="${s//\\/\\\\}"
    s="${s//\"/\\\"}"
    printf '"%s"' "$s"
}

update_toml_key() {
    local file="$1"
    local section="$2"
    local key="$3"
    local raw_val="$4"
    local tmp
    tmp="$(mktemp)"
    TOML_SEC="$section" TOML_KEY="$key" TOML_VAL="$raw_val" awk '
        BEGIN {
            sec = ENVIRON["TOML_SEC"]
            key = ENVIRON["TOML_KEY"]
            val = ENVIRON["TOML_VAL"]
            in_sec = 0
            replaced = 0
        }
        /^[[:space:]]*\[[^]]+\][[:space:]]*$/ {
            line = $0
            gsub(/^[[:space:]]*\[|\][[:space:]]*$/, "", line)
            if (in_sec && !replaced) {
                print key " = " val
                replaced = 1
            }
            in_sec = (line == sec)
            print $0
            next
        }
        {
            if (in_sec && !replaced && $0 ~ "^[[:space:]]*" key "[[:space:]]*=") {
                print key " = " val
                replaced = 1
                next
            }
            print $0
        }
        END {
            if (in_sec && !replaced) {
                print key " = " val
            }
        }
    ' "$file" > "$tmp"
    mv "$tmp" "$file"
}

prompt_default() {
    local prompt_text="$1"
    local default_val="$2"
    local reply=""
    if [[ -n "$default_val" ]]; then
        read -r -p "${prompt_text} [${default_val}]: " reply || true
    else
        read -r -p "${prompt_text}: " reply || true
    fi
    if [[ -z "$reply" ]]; then
        printf '%s' "$default_val"
    else
        printf '%s' "$reply"
    fi
}

prompt_secret() {
    local prompt_text="$1"
    local reply=""
    read -r -s -p "${prompt_text}: " reply || true
    printf '\n' >&2
    printf '%s' "$reply"
}

prompt_yes_no() {
    local prompt_text="$1"
    local default_yn="$2" # "y" or "n"
    local hint="[y/N]"
    [[ "$default_yn" == "y" ]] && hint="[Y/n]"
    local reply=""
    read -r -p "${prompt_text} ${hint}: " reply || true
    reply="${reply:-$default_yn}"
    case "$reply" in
        [Yy]|[Yy][Ee][Ss]) return 0 ;;
        *) return 1 ;;
    esac
}

is_interactive() {
    if [[ "$INTERACTIVE" == "no" || "$DRY_RUN" -eq 1 || -n "$DESTDIR" ]]; then
        return 1
    fi
    if [[ "$INTERACTIVE" == "yes" ]]; then
        [[ -t 0 ]] && return 0
        return 1
    fi
    [[ -t 0 ]] && return 0
    return 1
}

configure_interactive() {
    local cfg_file="$1"
    local had_existing="$2"

    echo ""
    log "=== Interactive Initial Setup (${cfg_file}) ==="
    log "Tip: Press Enter to keep defaults, or skip this step and use the Web Console"
    log "     (including the 21,000+ Repeater Directory search) at http://127.0.0.1:8080 after install."
    if [[ "$had_existing" -eq 1 && "$INTERACTIVE" != "yes" ]]; then
        if ! prompt_yes_no "Existing config found. Reconfigure defaults interactively?" "n"; then
            log "Keeping existing configuration in ${cfg_file}."
            return 0
        fi
    else
        if ! prompt_yes_no "Configure receiver frequency, voter credentials, and Web GUI now?" "y"; then
            log "Skipped interactive config (you can edit ${cfg_file} or use the Web GUI anytime)."
            return 0
        fi
    fi

    local def_backend def_freq_hz def_freq_mhz def_ctcss def_web def_vhost def_vport
    def_backend="$(read_toml_key "$cfg_file" "sdr" "backend")"
    [[ -z "$def_backend" || "$def_backend" == "synth" ]] && def_backend="rtlsdr"
    def_freq_hz="$(read_toml_key "$cfg_file" "sdr" "frequency_hz")"
    def_freq_mhz="$(awk -v f="${def_freq_hz:-146520000}" 'BEGIN { v = f + 0; if (v >= 1000000) printf "%.4f\n", v/1000000; else print "146.520" }')"
    def_ctcss="$(read_toml_key "$cfg_file" "squelch" "ctcss_hz")"
    [[ -z "$def_ctcss" ]] && def_ctcss="100.0"
    def_web="$(read_toml_key "$cfg_file" "telemetry" "web_listen")"
    [[ -z "$def_web" || "$def_web" == "127.0.0.1:8080" ]] && def_web="0.0.0.0:8080"
    def_vhost="$(read_toml_key "$cfg_file" "voter" "host")"
    [[ -z "$def_vhost" ]] && def_vhost="127.0.0.1"
    def_vport="$(read_toml_key "$cfg_file" "voter" "port")"
    [[ -z "$def_vport" ]] && def_vport="1667"

    local backend freq_in freq_hz ctcss_in web_listen voter_en voter_host voter_port voter_cpass voter_hpass
    backend="$(prompt_default "SDR backend (rtlsdr / rtl_tcp / synth)" "$def_backend")"
    case "$backend" in
        rtlsdr|rtl_tcp|synth|file) ;;
        *) warn "Unrecognized backend '$backend'; using 'rtlsdr'."; backend="rtlsdr" ;;
    esac

    freq_in="$(prompt_default "RX Frequency in MHz (e.g. 146.520) or Hz" "$def_freq_mhz")"
    freq_hz="$(awk -v f="$freq_in" 'BEGIN {
        v = f + 0
        if (v <= 0) { print 146520000 }
        else if (v < 1000000) { printf "%.0f\n", v * 1000000 }
        else { printf "%.0f\n", v }
    }')"

    ctcss_in="$(prompt_default "PL / CTCSS tone in Hz (0 for noise squelch only)" "$def_ctcss")"
    web_listen="$(prompt_default "Web GUI listen address (0.0.0.0:8080 for LAN+local, 127.0.0.1:8080 local only)" "$def_web")"

    update_toml_key "$cfg_file" "sdr" "backend" "$(toml_escape_string "$backend")"
    update_toml_key "$cfg_file" "sdr" "frequency_hz" "$freq_hz"
    if [[ "$backend" == "rtlsdr" || "$backend" == "rtl_tcp" ]]; then
        update_toml_key "$cfg_file" "sdr" "sample_rate_hz" "288000"
    fi
    if [[ "$backend" == "rtl_tcp" ]]; then
        local tcp_addr
        tcp_addr="$(prompt_default "Remote rtl_tcp server address (host:port)" "127.0.0.1:1234")"
        update_toml_key "$cfg_file" "sdr" "rtl_tcp_addr" "$(toml_escape_string "$tcp_addr")"
    fi

    if awk -v c="$ctcss_in" 'BEGIN { exit !((c+0) > 0) }'; then
        update_toml_key "$cfg_file" "squelch" "mode" '"ctcss"'
        update_toml_key "$cfg_file" "squelch" "ctcss_hz" "$ctcss_in"
    else
        update_toml_key "$cfg_file" "squelch" "mode" '"noise"'
        update_toml_key "$cfg_file" "squelch" "ctcss_hz" "0.0"
    fi

    update_toml_key "$cfg_file" "telemetry" "web_enabled" "true"
    update_toml_key "$cfg_file" "telemetry" "web_listen" "$(toml_escape_string "$web_listen")"

    voter_cpass=""
    if prompt_yes_no "Configure AllStarLink chan_voter connection now?" "y"; then
        voter_host="$(prompt_default "Voter Server IP / Host" "$def_vhost")"
        voter_port="$(prompt_default "Voter UDP Port (ASL3: 1667, ASL2: 667)" "$def_vport")"
        voter_cpass="$(prompt_secret "Voter Client Password (from voter.conf; leave blank to keep existing)")"
        voter_hpass="$(prompt_secret "Voter Host Password (optional; leave blank to keep existing)")"

        update_toml_key "$cfg_file" "voter" "enabled" "true"
        update_toml_key "$cfg_file" "voter" "host" "$(toml_escape_string "$voter_host")"
        update_toml_key "$cfg_file" "voter" "port" "$voter_port"
        if [[ -n "$voter_cpass" || "$had_existing" -eq 0 ]]; then
            update_toml_key "$cfg_file" "voter" "client_password" "$(toml_escape_string "$voter_cpass")"
        fi
        if [[ -n "$voter_hpass" || "$had_existing" -eq 0 ]]; then
            update_toml_key "$cfg_file" "voter" "host_password" "$(toml_escape_string "$voter_hpass")"
        fi
    else
        update_toml_key "$cfg_file" "voter" "enabled" "false"
    fi

    if [[ -n "$voter_cpass" ]]; then
        chmod 0600 "$cfg_file"
    else
        chmod 0644 "$cfg_file"
    fi

    CONFIGURED_WEB_LISTEN="$web_listen"
    log "Saved configuration to ${cfg_file} (backend=${backend}, freq=${freq_hz} Hz, PL=${ctcss_in} Hz, web=${web_listen})."
}

detect_os
detect_arch
log "Detected OS: ${OS_PRETTY} (family=${OS_FAMILY}), Architecture: ${ARCH}"

if [[ "$CHECK_DEPS_ONLY" -eq 1 ]]; then
    if check_dependencies "audit"; then
        log "All checked dependencies are present."
        exit 0
    else
        warn "One or more dependencies are missing. Run 'sudo ./install.sh' to install them."
        exit 1
    fi
fi

check_dependencies "pre-install" || true

require_root_if_needed
install_apt_dependencies
resolve_source_dir

# Ensure RTL-SDR DVB kernel driver won't block USB dongles on Debian/Ubuntu/Mint/RPi
if [[ "$DRY_RUN" -eq 0 && -z "$DESTDIR" && "$INSTALL_DEPS" -eq 1 ]]; then
    if [[ -d /etc/modprobe.d && ! -f /etc/modprobe.d/blacklist-rtlsdr.conf ]]; then
        cat > /etc/modprobe.d/blacklist-rtlsdr.conf <<'EOF'
# Prevent Linux DVB TV driver from claiming RTL-SDR USB dongles used by sdr-voter
blacklist dvb_usb_rtl28xxu
blacklist rtl2832
blacklist rtl2830
EOF
        log "Installed RTL-SDR kernel driver blacklist: /etc/modprobe.d/blacklist-rtlsdr.conf"
    fi
    if command -v lsmod >/dev/null 2>&1 && lsmod 2>/dev/null | grep -q '^dvb_usb_rtl28xxu'; then
        if modprobe -r dvb_usb_rtl28xxu 2>/dev/null; then
            log "Unloaded conflicting kernel driver dvb_usb_rtl28xxu."
        else
            warn "Could not unload dvb_usb_rtl28xxu automatically; unplug/replug dongle or reboot."
        fi
    fi
fi

BIN_DIR="${DESTDIR}${PREFIX}/bin"
CONF_DIR="${DESTDIR}${ETC_DIR}"
UNIT_DIR="${DESTDIR}${SYSTEMD_DIR}"
STATE_PATH="${DESTDIR}${STATE_DIR}"
CONFIGURED_WEB_LISTEN="127.0.0.1:8080"

if [[ "$DRY_RUN" -eq 1 ]]; then
    log "[dry-run] Would install binary      -> ${BIN_DIR}/sdr-voter"
    log "[dry-run] Would install uninstaller -> ${BIN_DIR}/sdr-voter-uninstall"
    log "[dry-run] Would install config      -> ${CONF_DIR}/sdr-voter.toml (if absent)"
    if [[ "$INSTALL_SERVICE" -eq 1 ]]; then
        log "[dry-run] Would install service     -> ${UNIT_DIR}/sdr-voter.service"
    fi
    exit 0
fi

verify_binary_arch() {
    local bin="$1"
    [[ -f "$bin" ]] || die "Binary not found: $bin"
    # Inspect ELF e_machine (bytes 18-19 little-endian) to prevent 203/EXEC wrong-arch installs.
    local em=""
    if command -v od >/dev/null 2>&1; then
        em="$(od -An -t u2 -j 18 -N 2 "$bin" 2>/dev/null | tr -d '[:space:]')"
    fi
    local bin_arch=""
    case "$em" in
        62)  bin_arch="amd64" ;;
        183) bin_arch="arm64" ;;
        40)  bin_arch="armhf" ;;
    esac
    if [[ -n "$bin_arch" && "$bin_arch" != "$ARCH" ]]; then
        die "Architecture mismatch! This host is ${ARCH} ($(uname -m)), but ${bin} was built for ${bin_arch}. Please download and extract the 'linux-${ARCH}.tar.gz' archive instead."
    fi
}

install -d -m 0755 "$BIN_DIR" "$CONF_DIR" "$STATE_PATH"
verify_binary_arch "${SRC_DIR}/sdr-voter"

if [[ -z "$DESTDIR" ]] && command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
    if systemctl is-active --quiet sdr-voter.service 2>/dev/null; then
        log "Stopping running sdr-voter.service for clean binary upgrade..."
        systemctl stop sdr-voter.service || true
    fi
fi

install -m 0755 "${SRC_DIR}/sdr-voter" "${BIN_DIR}/sdr-voter"
log "Installed binary: ${BIN_DIR}/sdr-voter"

if [[ -f "${SRC_DIR}/uninstall.sh" ]]; then
    install -m 0755 "${SRC_DIR}/uninstall.sh" "${BIN_DIR}/sdr-voter-uninstall"
    log "Installed uninstaller: ${BIN_DIR}/sdr-voter-uninstall"
fi

HAD_EXISTING_CONFIG=0
if [[ -f "${SRC_DIR}/sdr-voter.example.toml" ]]; then
    install -m 0644 "${SRC_DIR}/sdr-voter.example.toml" "${CONF_DIR}/sdr-voter.example.toml"
    if [[ ! -f "${CONF_DIR}/sdr-voter.toml" ]]; then
        install -m 0644 "${SRC_DIR}/sdr-voter.example.toml" "${CONF_DIR}/sdr-voter.toml"
        log "Created default config: ${CONF_DIR}/sdr-voter.toml"
    else
        HAD_EXISTING_CONFIG=1
        log "Preserved existing config: ${CONF_DIR}/sdr-voter.toml"
    fi
fi

if [[ -f "${CONF_DIR}/sdr-voter.toml" ]] && is_interactive; then
    configure_interactive "${CONF_DIR}/sdr-voter.toml" "$HAD_EXISTING_CONFIG"
fi

if [[ "$INSTALL_SERVICE" -eq 1 && -f "${SRC_DIR}/sdr-voter.service" ]]; then
    install -d -m 0755 "$UNIT_DIR"
    sed "s|/usr/local/bin/sdr-voter|${PREFIX}/bin/sdr-voter|g" \
        "${SRC_DIR}/sdr-voter.service" > "${UNIT_DIR}/sdr-voter.service"
    chmod 0644 "${UNIT_DIR}/sdr-voter.service"
    log "Installed systemd unit: ${UNIT_DIR}/sdr-voter.service"

    if [[ -z "$DESTDIR" ]] && command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
        systemctl daemon-reload || true
        if [[ "$ENABLE_SERVICE" -eq 0 ]] && is_interactive; then
            if prompt_yes_no "Enable and start sdr-voter.service now (auto-starts on boot)?" "y"; then
                ENABLE_SERVICE=1
            fi
        fi
        if [[ "$ENABLE_SERVICE" -eq 1 ]]; then
            systemctl enable sdr-voter.service
            systemctl restart sdr-voter.service
            log "Enabled and started sdr-voter.service (status: $(systemctl is-active sdr-voter.service || true))"
        else
            log "Service installed (not started). Start with: sudo systemctl enable --now sdr-voter.service"
        fi
    fi
fi

cat > "${STATE_PATH}/install.meta" <<EOF
PREFIX=${PREFIX}
ETC_DIR=${ETC_DIR}
SYSTEMD_DIR=${SYSTEMD_DIR}
ARCH=${ARCH}
EOF

echo ""
check_dependencies "post-install" || true
echo ""

# Read actual web_listen from config so upgrades display the real configured port (e.g. 8888).
FINAL_WEB_LISTEN="$(read_toml_key "${CONF_DIR}/sdr-voter.toml" "telemetry" "web_listen")"
[[ -z "$FINAL_WEB_LISTEN" ]] && FINAL_WEB_LISTEN="$CONFIGURED_WEB_LISTEN"

log "Installation complete!"
if [[ "$FINAL_WEB_LISTEN" == 0.0.0.0:* || "$FINAL_WEB_LISTEN" == :* ]]; then
    web_port="${FINAL_WEB_LISTEN##*:}"
    log "Web Console (local):  http://127.0.0.1:${web_port}"
    if command -v hostname >/dev/null 2>&1; then
        host_ip="$(hostname -I 2>/dev/null | awk '{print $1}')"
        if [[ -n "$host_ip" ]]; then
            log "Web Console (LAN):    http://${host_ip}:${web_port}"
        fi
    fi
else
    log "Web Console:          http://${FINAL_WEB_LISTEN}"
fi
log "Next step: Open the Web Console above, click 'Setup Initial Admin', and use the"
log "           built-in 21,000+ Repeater Directory to search & configure your frequency, PL, and Voter."
log "Config file:  ${CONF_DIR}/sdr-voter.toml"
log "Service logs: sudo journalctl -u sdr-voter.service -f"
log "To uninstall: sudo ${PREFIX}/bin/sdr-voter-uninstall [--all]"
