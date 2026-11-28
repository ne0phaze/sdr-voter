#!/usr/bin/env bash
set -euo pipefail

# Clean uninstaller for sdr-voter (ideal for removing test installations cleanly).

PREFIX="/usr/local"
ETC_DIR="/etc/sdr-voter"
STATE_DIR="/var/lib/sdr-voter"
SYSTEMD_DIR="/etc/systemd/system"
DESTDIR=""
PURGE_CONFIG=0
PURGE_DEPS=0
DRY_RUN=0

usage() {
    cat <<'EOF'
Usage: uninstall.sh [OPTIONS]

Cleanly removes sdr-voter binaries and systemd service from this host.

Options:
  --prefix <dir>      Install prefix used during install (default: /usr/local)
  --destdir <dir>     Optional staging root directory (for testing)
  --purge             Also remove /etc/sdr-voter configuration files and state directory
  --purge-deps        Also remove Debian/Ubuntu apt packages that install.sh added
  --all               Equivalent to --purge --purge-deps (full cleanup)
  --dry-run           Show what would be removed without modifying files
  -h, --help          Show this help message
EOF
}

log() { printf '[sdr-voter-uninstall] %s\n' "$*"; }
die() { printf '[sdr-voter-uninstall] ERROR: %s\n' "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --prefix)     PREFIX="$2"; shift 2 ;;
        --destdir)    DESTDIR="$2"; shift 2 ;;
        --purge)      PURGE_CONFIG=1; shift ;;
        --purge-deps) PURGE_DEPS=1; shift ;;
        --all)        PURGE_CONFIG=1; PURGE_DEPS=1; shift ;;
        --dry-run)    DRY_RUN=1; shift ;;
        -h|--help)    usage; exit 0 ;;
        *)            die "Unknown argument: $1 (use --help)" ;;
    esac
done

if [[ -z "$DESTDIR" && "$DRY_RUN" -eq 0 && "$(id -u)" -ne 0 ]]; then
    die "Please run with sudo or as root (or pass --destdir <dir> for a staged uninstall)."
fi

META_FILE="${DESTDIR}${STATE_DIR}/install.meta"
if [[ -r "$META_FILE" ]]; then
    # shellcheck disable=SC1090
    . "$META_FILE"
fi

BIN_PATH="${DESTDIR}${PREFIX}/bin/sdr-voter"
UNINST_PATH="${DESTDIR}${PREFIX}/bin/sdr-voter-uninstall"
UNIT_PATH="${DESTDIR}${SYSTEMD_DIR}/sdr-voter.service"
CONF_PATH="${DESTDIR}${ETC_DIR}"
STATE_PATH="${DESTDIR}${STATE_DIR}"
PKG_STATE="${STATE_PATH}/installed-packages"

remove_file() {
    local target="$1"
    if [[ -e "$target" || -L "$target" ]]; then
        if [[ "$DRY_RUN" -eq 1 ]]; then
            log "[dry-run] Would remove: $target"
        else
            rm -f "$target"
            log "Removed: $target"
        fi
    fi
}

# 1. Stop and disable systemd service if active on live host
if [[ -z "$DESTDIR" ]] && command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
    if systemctl list-unit-files sdr-voter.service >/dev/null 2>&1; then
        if [[ "$DRY_RUN" -eq 1 ]]; then
            log "[dry-run] Would stop and disable sdr-voter.service"
        else
            systemctl disable --now sdr-voter.service >/dev/null 2>&1 || true
            log "Stopped and disabled sdr-voter.service"
        fi
    fi
fi

# 2. Remove systemd unit and binaries
remove_file "$UNIT_PATH"
if [[ -z "$DESTDIR" && "$DRY_RUN" -eq 0 ]] && command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; then
    systemctl daemon-reload >/dev/null 2>&1 || true
fi

remove_file "$BIN_PATH"
remove_file "$UNINST_PATH"

# 3. Optionally remove apt packages installed by install.sh
if [[ "$PURGE_DEPS" -eq 1 ]]; then
    if [[ -f "$PKG_STATE" && -s "$PKG_STATE" ]]; then
        mapfile -t pkgs < "$PKG_STATE"
        if [[ "${#pkgs[@]}" -gt 0 ]]; then
            if [[ "$DRY_RUN" -eq 1 || -n "$DESTDIR" ]]; then
                log "[dry-run/staged] Would remove installer-added apt packages: ${pkgs[*]}"
            elif command -v apt-get >/dev/null 2>&1; then
                log "Removing apt packages previously installed by sdr-voter: ${pkgs[*]}"
                DEBIAN_FRONTEND=noninteractive apt-get remove -y "${pkgs[@]}"
                DEBIAN_FRONTEND=noninteractive apt-get autoremove -y
            fi
        fi
    else
        log "No installer-added apt packages recorded in ${PKG_STATE}."
    fi
fi

# 4. Optionally purge config and state directories
if [[ "$PURGE_CONFIG" -eq 1 ]]; then
    for dir in "$CONF_PATH" "$STATE_PATH"; do
        if [[ -d "$dir" ]]; then
            if [[ "$DRY_RUN" -eq 1 ]]; then
                log "[dry-run] Would remove directory: $dir"
            else
                rm -rf "$dir"
                log "Removed directory: $dir"
            fi
        fi
    done
else
    if [[ -d "$CONF_PATH" ]]; then
        log "Kept configuration directory: ${CONF_PATH} (pass --purge or --all to remove)"
    fi
fi

log "Uninstall complete."
