#!/usr/bin/env python3
"""
sdr-voter-watchdog: Automatic failover, configurable idle auto-failback, downtime tracking,
and authenticated remote control for AllStarLink chan_voter.

Monitors an sdr-voter instance (e.g. site_sdr) via its public health endpoint AND Asterisk's
`voter ping <client> 1`. If sdr-voter crashes, loses network, stalls, loses voter auth, or
gets stuck keyed (stuck COR), atomically switches /etc/asterisk/voter.conf to the backup
hardware RTCM (e.g. site_rtcm) and reloads chan_voter.so without restarting Asterisk.

Tracks exact offline downtime, logs recovery duration to journald, and posts Discord embeds
for failover, back-online downtime summary, auto-failback, and admin policy changes.

When CONTROL_API_KEY is configured, serves a lightweight authenticated HTTP API:
  - GET  /api/watchdog/status
  - POST /api/watchdog/switch  {"target": "primary"|"backup", "actor": "..."}
  - POST /api/watchdog/config  {"auto_failback": true|false, "actor": "..."}
"""

import hmac
import json
import logging
import os
import re
import shutil
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s [sdr-voter-watchdog] %(levelname)s: %(message)s",
    stream=sys.stdout,
)
log = logging.getLogger("sdr-voter-watchdog")

# Configuration (loaded from environment / /etc/sdr-voter-watchdog.env)
SDR_STATE_URL = os.environ.get("SDR_STATE_URL", "http://127.0.0.1:8888/api/public/state")
VOTER_CONF = os.environ.get("VOTER_CONF", "/etc/asterisk/voter.conf")
VOTER_INSTANCE = os.environ.get("VOTER_INSTANCE", "50000")
PRIMARY_CLIENT = os.environ.get("PRIMARY_CLIENT", "site_sdr")
BACKUP_CLIENT = os.environ.get("BACKUP_CLIENT", "site_rtcm")
POLL_INTERVAL_SEC = float(os.environ.get("POLL_INTERVAL_SEC", "5"))
HTTP_TIMEOUT_SEC = float(os.environ.get("HTTP_TIMEOUT_SEC", "2.5"))
FAIL_THRESHOLD = int(os.environ.get("FAIL_THRESHOLD", "3"))
SWITCH_GRACE_SEC = float(os.environ.get("SWITCH_GRACE_SEC", "20"))
FAILBACK_HEALTHY_SEC = float(os.environ.get("FAILBACK_HEALTHY_SEC", "300"))
STUCK_COR_SEC = float(os.environ.get("STUCK_COR_SEC", "240"))
AUTO_FAILBACK_DEFAULT = os.environ.get("AUTO_FAILBACK", "true").lower() in ("1", "true", "yes", "on")
PAUSE_FILE = os.environ.get("PAUSE_FILE", "/etc/sdr-voter-watchdog.paused")
STATE_FILE = os.environ.get("STATE_FILE", "/etc/sdr-voter-watchdog.state.json")
DISCORD_WEBHOOK_URL = os.environ.get("DISCORD_WEBHOOK_URL", "").strip()
NODE_LABEL = os.environ.get("NODE_LABEL", os.uname().nodename)

# Authenticated Control API (disabled if CONTROL_API_KEY is empty — fail-closed)
CONTROL_LISTEN = os.environ.get("CONTROL_LISTEN", "0.0.0.0:8889").strip()
CONTROL_API_KEY = os.environ.get("CONTROL_API_KEY", "").strip()
CONTROL_ALLOW_IPS = {
    ip.strip()
    for ip in os.environ.get("CONTROL_ALLOW_IPS", "127.0.0.1,::1").split(",")
    if ip.strip()
}

STOP = False
STATE_LOCK = threading.RLock()

# Shared runtime state protected by STATE_LOCK
RT = {
    "override": "auto",  # "auto" | "manual_backup"
    "auto_failback": AUTO_FAILBACK_DEFAULT,
    "last_switch_mono": time.monotonic(),
    "last_switch_at": "",
    "last_switch_by": "",
    "last_reason": "",
    "fail_streak": 0,
    "healthy_since_mono": None,
    # Downtime / outage tracking
    "sdr_online": True,
    "first_fail_utc": "",
    "first_fail_mono": None,
    "outage_started_utc": "",
    "outage_started_mono": None,
    "failover_started_utc": "",
    "failover_started_mono": None,
    "last_downtime_sec": 0,
    "last_downtime_at": "",
}


def handle_signal(signum, _frame):
    global STOP
    log.info("Received signal %d; shutting down cleanly.", signum)
    STOP = True


def format_duration(seconds: float) -> str:
    sec = max(0, int(round(seconds)))
    days, rem = divmod(sec, 86400)
    hours, rem = divmod(rem, 3600)
    mins, secs = divmod(rem, 60)
    parts = []
    if days:
        parts.append(f"{days}d")
    if hours or days:
        parts.append(f"{hours}h")
    if mins or hours or days:
        parts.append(f"{mins}m")
    parts.append(f"{secs}s")
    return " ".join(parts)


def fmt_local_and_utc(iso_utc: str) -> str:
    if not iso_utc:
        return "unknown"
    try:
        dt_utc = datetime.fromisoformat(iso_utc.replace("Z", "+00:00"))
        dt_loc = dt_utc.astimezone()
        tzname = dt_loc.tzname() or "local"
        return f"{dt_loc.strftime('%Y-%m-%d %H:%M:%S')} {tzname} ({dt_utc.strftime('%H:%M:%S')} UTC)"
    except Exception:
        return iso_utc


def elapsed_since_iso_or_mono(iso_utc: str, mono_ts):
    if mono_ts is not None:
        return max(0.0, time.monotonic() - mono_ts)
    if iso_utc:
        try:
            dt = datetime.fromisoformat(iso_utc.replace("Z", "+00:00"))
            return max(0.0, (datetime.now(timezone.utc) - dt).total_seconds())
        except Exception:
            pass
    return 0.0


def load_persisted_state():
    try:
        with open(STATE_FILE, "r", encoding="utf-8") as f:
            data = json.load(f)
        if isinstance(data, dict):
            with STATE_LOCK:
                ov = data.get("override", "auto")
                if ov in ("auto", "manual_backup"):
                    RT["override"] = ov
                if isinstance(data.get("auto_failback"), bool):
                    RT["auto_failback"] = data["auto_failback"]
                for k in (
                    "last_switch_at",
                    "last_switch_by",
                    "last_reason",
                    "outage_started_utc",
                    "failover_started_utc",
                    "last_downtime_at",
                ):
                    if isinstance(data.get(k), str):
                        RT[k] = data[k]
                if isinstance(data.get("last_downtime_sec"), (int, float)):
                    RT["last_downtime_sec"] = int(max(0, data["last_downtime_sec"]))
                if RT["outage_started_utc"]:
                    RT["sdr_online"] = False
    except FileNotFoundError:
        pass
    except Exception as exc:
        log.warning("Could not load state file %s: %s", STATE_FILE, exc)


def save_persisted_state():
    with STATE_LOCK:
        payload = {
            "override": RT["override"],
            "auto_failback": RT["auto_failback"],
            "last_switch_at": RT["last_switch_at"],
            "last_switch_by": RT["last_switch_by"],
            "last_reason": RT["last_reason"],
            "outage_started_utc": RT["outage_started_utc"],
            "failover_started_utc": RT["failover_started_utc"],
            "last_downtime_sec": RT["last_downtime_sec"],
            "last_downtime_at": RT["last_downtime_at"],
        }
    tmp = STATE_FILE + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(payload, f, indent=2)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, 0o600)
        os.replace(tmp, STATE_FILE)
    except Exception as exc:
        log.warning("Could not save state file %s: %s", STATE_FILE, exc)


def send_discord(title: str, description: str, color: int):
    if not DISCORD_WEBHOOK_URL:
        return
    payload = {
        "embeds": [
            {
                "title": title,
                "description": description,
                "color": color,
                "footer": {"text": f"sdr-voter-watchdog · {NODE_LABEL} (node {VOTER_INSTANCE})"},
                "timestamp": datetime.now(timezone.utc).isoformat(),
            }
        ]
    }
    data = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        DISCORD_WEBHOOK_URL,
        data=data,
        headers={
            "Content-Type": "application/json",
            "User-Agent": "sdr-voter-watchdog/1.0",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            _ = resp.read()
    except Exception as exc:
        log.warning("Discord webhook failed: %s", exc)


def fetch_sdr_state():
    req = urllib.request.Request(
        SDR_STATE_URL,
        headers={"User-Agent": "sdr-voter-watchdog/1.0"},
        method="GET",
    )
    try:
        with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT_SEC) as resp:
            if resp.status != 200:
                return None, f"HTTP {resp.status}"
            data = json.loads(resp.read().decode("utf-8"))
            return data, ""
    except urllib.error.URLError as exc:
        return None, f"HTTP unreachable ({exc.reason})"
    except Exception as exc:
        return None, f"HTTP/JSON error ({exc})"


def check_asterisk_client_connected(client_name: str):
    """
    Uses `asterisk -rx "voter ping <client> 1"` which exits cleanly with zero log spam
    (unlike `voter display` which logs a hangup warning when killed).
    Returns (connected: bool, ok: bool).
    """
    try:
        res = subprocess.run(
            ["asterisk", "-rx", f"voter ping {client_name} 1"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=3.0,
        )
    except Exception as exc:
        log.warning("Failed to run asterisk voter ping: %s", exc)
        return False, False

    out = (res.stdout + " " + res.stderr).strip()
    if "Unable to connect to remote asterisk" in out:
        return False, False
    if "not found or not connected" in out.lower():
        return False, True
    return res.returncode == 0, True


def query_asterisk_voter_display():
    """
    Captures one snapshot of `asterisk -rx "voter display <instance>"`.
    Used sparingly (only right before auto-failback) to verify backup RTCM is idle.
    Returns (active_clients: set[str], rssi_by_client: dict[str, int], ok: bool).
    """
    cmd = ["asterisk", "-rx", f"voter display {VOTER_INSTANCE}"]
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=1.0,
        )
        output = proc.stdout
    except subprocess.TimeoutExpired as exc:
        output = exc.stdout.decode("utf-8", errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
    except Exception as exc:
        log.warning("Failed to run asterisk voter display: %s", exc)
        return set(), {}, False

    if f"Voter Instance {VOTER_INSTANCE} Display:" not in output:
        return set(), {}, False

    blocks = output.split(f"Voter Instance {VOTER_INSTANCE} Display:")
    latest = blocks[-1]

    active_clients = set()
    rssi_by_client = {}
    in_active = False
    for line in latest.splitlines():
        s = line.strip()
        if s.startswith("Active Clients:"):
            in_active = True
            continue
        if s.startswith("Inactive Clients:"):
            in_active = False
            continue
        if in_active and "--" in s:
            name = s.split("--", 1)[0].strip()
            if name:
                active_clients.add(name)
        m = re.match(r"^\s*([A-Za-z0-9_-]+)\s+\|.*\|\s+\[\s*(\d+)\s*\]", line)
        if m:
            rssi_by_client[m.group(1)] = int(m.group(2))

    return active_clients, rssi_by_client, True


VOTER_DIRECTIVES = {
    "port", "buflen", "utos", "streams", "hostdeemp", "plfilter", "txctcss",
    "txctcsslevel", "txtoctype", "thresholds", "linger", "gtxgain", "mixminus",
    "master", "password", "linger_time", "voter_type",
}


def read_voter_conf_metadata():
    """
    Enumerates [general] port and all configured voter client names inside [VOTER_INSTANCE]
    (never returning passwords) so paired sdr-voter instances can auto-populate metadata.
    """
    voter_port = 1667
    clients = []
    seen = set()
    section = ""
    line_pat = re.compile(r"^\s*(;?)\s*([A-Za-z0-9_-]+)\s*=\s*(.*)$")
    try:
        with open(VOTER_CONF, "r", encoding="utf-8") as f:
            for raw in f:
                stripped = raw.strip()
                if not stripped:
                    continue
                if stripped.startswith("[") and stripped.endswith("]"):
                    section = stripped[1:-1].strip()
                    continue
                m = line_pat.match(raw)
                if not m:
                    continue
                commented = m.group(1) == ";"
                key = m.group(2).strip()
                val = m.group(3).split(";", 1)[0].strip()
                if section.lower() == "general":
                    if not commented and key.lower() == "port":
                        try:
                            p = int(val)
                            if 1 <= p <= 65535:
                                voter_port = p
                        except ValueError:
                            pass
                    continue
                if section != VOTER_INSTANCE:
                    continue
                if key.lower() in VOTER_DIRECTIVES or not val:
                    continue
                if key in seen:
                    continue
                seen.add(key)
                flags = [tok.strip().lower() for tok in val.split(",")[1:]]
                clients.append({
                    "name": key,
                    "enabled": not commented,
                    "transmit": "transmit" in flags,
                })
    except OSError:
        pass
    return voter_port, clients


def read_active_config_mode():
    """Inspects VOTER_CONF [VOTER_INSTANCE] to determine whether primary or backup is enabled."""
    in_stanza = False
    primary_enabled = False
    backup_enabled = False
    p_pat = re.compile(rf"^\s*(;?)\s*{re.escape(PRIMARY_CLIENT)}\s*=")
    b_pat = re.compile(rf"^\s*(;?)\s*{re.escape(BACKUP_CLIENT)}\s*=")
    with open(VOTER_CONF, "r", encoding="utf-8") as f:
        for line in f:
            stripped = line.strip()
            if stripped.startswith("[") and stripped.endswith("]"):
                in_stanza = stripped[1:-1].strip() == VOTER_INSTANCE
                continue
            if not in_stanza:
                continue
            mp = p_pat.match(line)
            if mp and mp.group(1) == "":
                primary_enabled = True
            mb = b_pat.match(line)
            if mb and mb.group(1) == "":
                backup_enabled = True

    if primary_enabled and not backup_enabled:
        return "primary"
    if backup_enabled and not primary_enabled:
        return "backup"
    if primary_enabled and backup_enabled:
        return "both"
    return "neither"


def switch_voter_conf(target_mode: str) -> bool:
    """
    Atomically toggles PRIMARY_CLIENT and BACKUP_CLIENT inside [VOTER_INSTANCE] of VOTER_CONF,
    then reloads chan_voter.so via Asterisk CLI.
    target_mode: 'primary' (enable PRIMARY_CLIENT, disable BACKUP_CLIENT)
              or 'backup'  (enable BACKUP_CLIENT, disable PRIMARY_CLIENT).
    """
    with STATE_LOCK:
        orig_backup = VOTER_CONF + ".watchdog-orig"
        if not os.path.exists(orig_backup):
            shutil.copy2(VOTER_CONF, orig_backup)

        st = os.stat(VOTER_CONF)
        with open(VOTER_CONF, "r", encoding="utf-8") as f:
            lines = f.readlines()

        in_stanza = False
        found_primary = False
        found_backup = False
        p_pat = re.compile(rf"^(\s*)(;?)(\s*{re.escape(PRIMARY_CLIENT)}\s*=.*)$")
        b_pat = re.compile(rf"^(\s*)(;?)(\s*{re.escape(BACKUP_CLIENT)}\s*=.*)$")

        new_lines = []
        for line in lines:
            stripped = line.strip()
            if stripped.startswith("[") and stripped.endswith("]"):
                in_stanza = stripped[1:-1].strip() == VOTER_INSTANCE
                new_lines.append(line)
                continue
            if in_stanza:
                mp = p_pat.match(line)
                if mp:
                    found_primary = True
                    prefix = "" if target_mode == "primary" else ";"
                    new_lines.append(f"{mp.group(1)}{prefix}{mp.group(3).lstrip()}\n")
                    continue
                mb = b_pat.match(line)
                if mb:
                    found_backup = True
                    prefix = "" if target_mode == "backup" else ";"
                    new_lines.append(f"{mb.group(1)}{prefix}{mb.group(3).lstrip()}\n")
                    continue
            new_lines.append(line)

        if not (found_primary and found_backup):
            log.error(
                "Could not locate both %s and %s in [%s] of %s; aborting switch.",
                PRIMARY_CLIENT,
                BACKUP_CLIENT,
                VOTER_INSTANCE,
                VOTER_CONF,
            )
            return False

        tmp_path = VOTER_CONF + ".watchdog.tmp"
        with open(tmp_path, "w", encoding="utf-8") as f:
            f.writelines(new_lines)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp_path, st.st_mode & 0o7777)
        os.chown(tmp_path, st.st_uid, st.st_gid)
        os.replace(tmp_path, VOTER_CONF)

        res = subprocess.run(
            ["asterisk", "-rx", "module reload chan_voter.so"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        out = (res.stdout + " " + res.stderr).strip()
        if res.returncode != 0 or "No such module" in out or "Unable to" in out:
            log.error("Asterisk chan_voter reload failed (rc=%d): %s", res.returncode, out)
            return False

        log.info("Switched %s [%s] to %s and reloaded chan_voter.so (%s)", VOTER_CONF, VOTER_INSTANCE, target_mode, out or "OK")
        return True


def build_status_dict():
    mode = read_active_config_mode()
    voter_port, clients = read_voter_conf_metadata()
    active_client = PRIMARY_CLIENT if mode == "primary" else (BACKUP_CLIENT if mode == "backup" else mode)
    connected, ast_ok = check_asterisk_client_connected(active_client) if active_client in (PRIMARY_CLIENT, BACKUP_CLIENT) else (False, False)
    now = time.monotonic()
    with STATE_LOCK:
        hs = RT["healthy_since_mono"]
        elapsed = int(max(0.0, now - hs)) if hs is not None else 0
        cur_outage_sec = 0
        if not RT["sdr_online"] and RT["outage_started_utc"]:
            cur_outage_sec = int(elapsed_since_iso_or_mono(RT["outage_started_utc"], RT["outage_started_mono"]))
        last_dt_sec = int(RT["last_downtime_sec"] or 0)
        return {
            "ok": True,
            "node": NODE_LABEL,
            "instance": VOTER_INSTANCE,
            "voter_port": voter_port,
            "primary_client": PRIMARY_CLIENT,
            "backup_client": BACKUP_CLIENT,
            "clients": clients,
            "active_mode": mode,
            "active_client": active_client,
            "active_client_connected": connected if ast_ok else None,
            "override": RT["override"],
            "paused": os.path.exists(PAUSE_FILE),
            "auto_failback": RT["auto_failback"],
            "failback_healthy_sec": int(FAILBACK_HEALTHY_SEC),
            "failback_elapsed_sec": elapsed,
            "fail_streak": RT["fail_streak"],
            "fail_threshold": FAIL_THRESHOLD,
            "sdr_online": RT["sdr_online"],
            "outage_started_at": RT["outage_started_utc"],
            "current_downtime_sec": cur_outage_sec,
            "last_downtime_sec": last_dt_sec,
            "last_downtime_human": format_duration(last_dt_sec) if last_dt_sec > 0 else "",
            "last_downtime_at": RT["last_downtime_at"],
            "last_reason": RT["last_reason"],
            "last_switch_at": RT["last_switch_at"],
            "last_switch_by": RT["last_switch_by"],
        }


def perform_manual_switch(target: str, actor: str):
    if target not in ("primary", "backup"):
        return False, "target must be 'primary' or 'backup'"
    actor_clean = re.sub(r"[^A-Za-z0-9_.\- ]", "", (actor or "operator"))[:48].strip() or "operator"

    with STATE_LOCK:
        cur_mode = read_active_config_mode()
        if target == "backup":
            if cur_mode != "backup":
                if not switch_voter_conf("backup"):
                    return False, "failed to update voter.conf or reload chan_voter.so"
            RT["override"] = "manual_backup"
            RT["last_switch_mono"] = time.monotonic()
            RT["last_switch_at"] = datetime.now(timezone.utc).isoformat()
            RT["last_switch_by"] = f"manual:{actor_clean}"
            RT["last_reason"] = f"Manual switch to hardware RTCM ({BACKUP_CLIENT}) by {actor_clean}"
            RT["fail_streak"] = 0
            RT["healthy_since_mono"] = None
            RT["failover_started_utc"] = ""
            RT["failover_started_mono"] = None
            save_persisted_state()
            log.info("Manual switch to backup (%s) requested by %s (override=manual_backup)", BACKUP_CLIENT, actor_clean)
            threading.Thread(
                target=send_discord,
                args=(
                    f"🔧 Manual Receiver Switch: {PRIMARY_CLIENT} → {BACKUP_CLIENT}",
                    f"Operator **{actor_clean}** manually switched site receiver to hardware RTCM **{BACKUP_CLIENT}**.\nAuto-failback is held until switched back to **{PRIMARY_CLIENT}**.",
                    0xF59E0B,
                ),
                daemon=True,
            ).start()
            return True, ""

        # target == "primary": switch to SDR voter and restore automatic failover protection.
        if cur_mode != "primary":
            if not switch_voter_conf("primary"):
                return False, "failed to update voter.conf or reload chan_voter.so"
        RT["override"] = "auto"
        RT["last_switch_mono"] = time.monotonic()
        RT["last_switch_at"] = datetime.now(timezone.utc).isoformat()
        RT["last_switch_by"] = f"manual:{actor_clean}"
        RT["last_reason"] = f"Manual switch to SDR voter ({PRIMARY_CLIENT}) by {actor_clean}"
        RT["fail_streak"] = 0
        RT["healthy_since_mono"] = None
        RT["failover_started_utc"] = ""
        RT["failover_started_mono"] = None
        save_persisted_state()
        log.info("Manual switch to primary (%s) requested by %s (override=auto)", PRIMARY_CLIENT, actor_clean)
        auto_fb_note = "enabled" if RT["auto_failback"] else "disabled (manual failback only)"
        threading.Thread(
            target=send_discord,
            args=(
                f"✅ Manual Receiver Switch: {BACKUP_CLIENT} → {PRIMARY_CLIENT}",
                f"Operator **{actor_clean}** switched site receiver back to **{PRIMARY_CLIENT} (sdr-voter)**.\nAutomatic failover protection is **active** (auto-failback: **{auto_fb_note}**).",
                0x22C55E,
            ),
            daemon=True,
        ).start()
        return True, ""


def update_policy(auto_failback, actor: str):
    if not isinstance(auto_failback, bool):
        return False, "auto_failback must be a boolean"
    actor_clean = re.sub(r"[^A-Za-z0-9_.\- ]", "", (actor or "admin"))[:48].strip() or "admin"
    with STATE_LOCK:
        prev = RT["auto_failback"]
        RT["auto_failback"] = auto_failback
        if not auto_failback:
            RT["healthy_since_mono"] = None
        save_persisted_state()
    if prev != auto_failback:
        state_lbl = "ENABLED" if auto_failback else "DISABLED"
        log.info("Admin %s set auto_failback=%s", actor_clean, auto_failback)
        threading.Thread(
            target=send_discord,
            args=(
                f"⚙️ Watchdog Policy Updated: Auto-Failback {state_lbl}",
                f"Admin **{actor_clean}** set **Auto-Failback** to **{state_lbl}**.\n"
                + (
                    f"After a failover to **{BACKUP_CLIENT}**, the watchdog will automatically return to **{PRIMARY_CLIENT}** once healthy for {format_duration(FAILBACK_HEALTHY_SEC)} and idle."
                    if auto_failback
                    else f"After a failover to **{BACKUP_CLIENT}**, the site will stay on hardware RTCM **{BACKUP_CLIENT}** until an operator switches back manually."
                ),
                0x38BDF8 if auto_failback else 0xF59E0B,
            ),
            daemon=True,
        ).start()
    return True, ""


class WatchdogControlHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def _send_json(self, code: int, obj: dict):
        body = json.dumps(obj).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _check_auth(self) -> bool:
        client_ip = (self.client_address[0] or "").strip()
        if client_ip.startswith("::ffff:"):
            client_ip = client_ip[7:]
        if CONTROL_ALLOW_IPS and client_ip not in CONTROL_ALLOW_IPS:
            log.warning("Control API rejected unauthorized IP: %s", client_ip)
            self._send_json(403, {"ok": False, "error": "client IP not allowed"})
            return False

        auth_hdr = (self.headers.get("Authorization") or "").strip()
        token = ""
        if auth_hdr.lower().startswith("bearer "):
            token = auth_hdr[7:].strip()
        if not token:
            token = (self.headers.get("X-Watchdog-Key") or "").strip()

        if not token or not CONTROL_API_KEY or not hmac.compare_digest(token, CONTROL_API_KEY):
            log.warning("Control API rejected invalid API key from %s", client_ip)
            self._send_json(401, {"ok": False, "error": "invalid or missing API key"})
            return False
        return True

    def _read_json_body(self):
        try:
            length = int(self.headers.get("Content-Length") or "0")
            if length < 0 or length > 8192:
                return None, "invalid content length"
            raw = self.rfile.read(length) if length > 0 else b"{}"
            return json.loads(raw.decode("utf-8")), ""
        except Exception:
            return None, "invalid JSON body"

    def do_GET(self):
        if not self._check_auth():
            return
        if self.path.split("?", 1)[0] == "/api/watchdog/status":
            self._send_json(200, build_status_dict())
            return
        self._send_json(404, {"ok": False, "error": "not found"})

    def do_POST(self):
        if not self._check_auth():
            return
        route = self.path.split("?", 1)[0]
        req, err = self._read_json_body()
        if err:
            self._send_json(400, {"ok": False, "error": err})
            return

        if route == "/api/watchdog/switch":
            target = str(req.get("target") or "").strip().lower()
            actor = str(req.get("actor") or "operator").strip()
            ok, serr = perform_manual_switch(target, actor)
            if not ok:
                self._send_json(400, {"ok": False, "error": serr})
                return
            self._send_json(200, build_status_dict())
            return

        if route == "/api/watchdog/config":
            if "auto_failback" not in req:
                self._send_json(400, {"ok": False, "error": "auto_failback field is required"})
                return
            actor = str(req.get("actor") or "admin").strip()
            ok, cerr = update_policy(req.get("auto_failback"), actor)
            if not ok:
                self._send_json(400, {"ok": False, "error": cerr})
                return
            self._send_json(200, build_status_dict())
            return

        self._send_json(404, {"ok": False, "error": "not found"})


def start_control_server():
    if not CONTROL_API_KEY:
        log.info("Control API disabled (CONTROL_API_KEY not set).")
        return None
    if ":" in CONTROL_LISTEN:
        host, port_s = CONTROL_LISTEN.rsplit(":", 1)
        port = int(port_s)
    else:
        host, port = "0.0.0.0", int(CONTROL_LISTEN)
    srv = ThreadingHTTPServer((host, port), WatchdogControlHandler)
    srv.daemon_threads = True
    t = threading.Thread(target=srv.serve_forever, kwargs={"poll_interval": 0.5}, daemon=True)
    t.start()
    log.info("Control API listening on %s:%d (allowlist=%s)", host, port, ",".join(sorted(CONTROL_ALLOW_IPS)) or "any")
    return srv


def main():
    signal.signal(signal.SIGTERM, handle_signal)
    signal.signal(signal.SIGINT, handle_signal)

    load_persisted_state()
    ctrl_srv = start_control_server()

    mode = read_active_config_mode()
    with STATE_LOCK:
        ov = RT["override"]
        auto_fb = RT["auto_failback"]
    log.info(
        "Started: instance=%s primary=%s backup=%s current_mode=%s override=%s auto_failback=%s (%ds) fail_threshold=%d",
        VOTER_INSTANCE,
        PRIMARY_CLIENT,
        BACKUP_CLIENT,
        mode,
        ov,
        auto_fb,
        int(FAILBACK_HEALTHY_SEC),
        FAIL_THRESHOLD,
    )

    last_frames = None
    stalled_polls = 0
    squelch_open_since_mono = None
    was_paused = False

    while not STOP:
        now = time.monotonic()
        now_utc_iso = datetime.now(timezone.utc).isoformat()

        if os.path.exists(PAUSE_FILE):
            if not was_paused:
                log.info("Watchdog paused (%s exists).", PAUSE_FILE)
                was_paused = True
            time.sleep(POLL_INTERVAL_SEC)
            continue
        if was_paused:
            log.info("Watchdog resumed (%s removed).", PAUSE_FILE)
            was_paused = False
            with STATE_LOCK:
                RT["fail_streak"] = 0
                RT["healthy_since_mono"] = None

        mode = read_active_config_mode()
        state, err = fetch_sdr_state()
        reasons = []
        # Track pure SDR host/service availability separately so downtime is accurately
        # measured even while sitting on backup RTCM (when voter.authenticated is paused).
        sdr_core_reasons = []

        if err or not isinstance(state, dict):
            msg = err or "empty state response"
            reasons.append(msg)
            sdr_core_reasons.append(msg)
            last_frames = None
            stalled_polls = 0
            squelch_open_since_mono = None
        else:
            running = bool(state.get("running"))
            voter_info = state.get("voter") or {}
            latest = state.get("latest") or {}
            frames = latest.get("frames_processed")
            squelch_open = bool(latest.get("squelch_open"))
            adc_clipped = bool(latest.get("adc_clipped"))

            if not running:
                msg = "sdr-voter receiver stopped (running=false)"
                reasons.append(msg)
                sdr_core_reasons.append(msg)
            if not voter_info.get("enabled"):
                msg = "sdr-voter voter client disabled"
                reasons.append(msg)
                sdr_core_reasons.append(msg)

            if frames is None:
                msg = "missing frames_processed telemetry"
                reasons.append(msg)
                sdr_core_reasons.append(msg)
            else:
                if last_frames is not None and frames == last_frames:
                    stalled_polls += 1
                    if stalled_polls >= 2:
                        msg = f"DSP/SDR stalled (frames_processed stuck at {frames})"
                        reasons.append(msg)
                        sdr_core_reasons.append(msg)
                else:
                    stalled_polls = 0
                last_frames = frames

            if squelch_open:
                if squelch_open_since_mono is None:
                    squelch_open_since_mono = now
                elif now - squelch_open_since_mono >= STUCK_COR_SEC:
                    msg = f"stuck squelch/COR open for >={int(STUCK_COR_SEC)}s"
                    reasons.append(msg)
                    sdr_core_reasons.append(msg)
            else:
                squelch_open_since_mono = None

            with STATE_LOCK:
                in_grace = (now - RT["last_switch_mono"]) < SWITCH_GRACE_SEC

            if mode == "primary" and not in_grace:
                if not voter_info.get("authenticated"):
                    reasons.append("sdr-voter reports voter.authenticated=false")
                connected, ast_ok = check_asterisk_client_connected(PRIMARY_CLIENT)
                if ast_ok and not connected:
                    reasons.append(f"{PRIMARY_CLIENT} not connected in Asterisk (voter ping)")
            elif mode == "backup":
                if adc_clipped:
                    reasons.append("sdr-voter reporting ADC clipping")

        # Track SDR online/offline transitions & log/notify exact downtime upon recovery.
        if sdr_core_reasons:
            with STATE_LOCK:
                if not RT["first_fail_utc"]:
                    RT["first_fail_utc"] = now_utc_iso
                    RT["first_fail_mono"] = now
                # If already on backup and SDR goes offline for 3 polls (~15s), mark outage started
                if mode == "backup" and RT["sdr_online"]:
                    RT["fail_streak"] += 1
                    if RT["fail_streak"] >= FAIL_THRESHOLD:
                        RT["sdr_online"] = False
                        RT["outage_started_utc"] = RT["first_fail_utc"]
                        RT["outage_started_mono"] = RT["first_fail_mono"]
                        save_persisted_state()
                        log.warning(
                            "SDR voter (%s) went offline while on backup (%s): %s (offline since %s)",
                            PRIMARY_CLIENT,
                            BACKUP_CLIENT,
                            "; ".join(sdr_core_reasons),
                            fmt_local_and_utc(RT["outage_started_utc"]),
                        )
        else:
            # SDR host/service is reachable and processing IQ frames!
            recovered_downtime = None
            with STATE_LOCK:
                was_offline = not RT["sdr_online"]
                if was_offline:
                    outage_start_iso = RT["outage_started_utc"] or RT["first_fail_utc"]
                    dt_sec = elapsed_since_iso_or_mono(outage_start_iso, RT["outage_started_mono"])
                    RT["sdr_online"] = True
                    RT["last_downtime_sec"] = int(round(dt_sec))
                    RT["last_downtime_at"] = now_utc_iso
                    RT["outage_started_utc"] = ""
                    RT["outage_started_mono"] = None
                    RT["first_fail_utc"] = ""
                    RT["first_fail_mono"] = None
                    cur_override = RT["override"]
                    cur_auto_fb = RT["auto_failback"]
                    save_persisted_state()
                    recovered_downtime = (dt_sec, outage_start_iso, cur_override, cur_auto_fb)
                else:
                    RT["first_fail_utc"] = ""
                    RT["first_fail_mono"] = None

            if recovered_downtime is not None:
                dt_sec, outage_start_iso, cur_override, cur_auto_fb = recovered_downtime
                dur_str = format_duration(dt_sec)
                if mode == "backup":
                    if cur_override == "manual_backup":
                        next_action = f"Manual RTCM hold is active — staying on **{BACKUP_CLIENT}** until switched manually."
                    elif not cur_auto_fb:
                        next_action = f"Auto-failback is **OFF** — staying on **{BACKUP_CLIENT}** until an admin switches back."
                    else:
                        next_action = f"Starting **{format_duration(FAILBACK_HEALTHY_SEC)}** stability soak before auto-failback to **{PRIMARY_CLIENT}**."
                else:
                    next_action = f"**{PRIMARY_CLIENT}** is active."

                log.info(
                    "SDR voter (%s) is BACK ONLINE — total offline downtime: %s (offline %s -> online %s). %s",
                    PRIMARY_CLIENT,
                    dur_str,
                    fmt_local_and_utc(outage_start_iso),
                    fmt_local_and_utc(now_utc_iso),
                    next_action.replace("**", ""),
                )
                send_discord(
                    f"🟢 SDR Voter Back Online — Downtime: {dur_str}",
                    f"**{PRIMARY_CLIENT} (sdr-voter)** has recovered and is back online.\n\n"
                    f"**Offline Since:** {fmt_local_and_utc(outage_start_iso)}\n"
                    f"**Back Online:** {fmt_local_and_utc(now_utc_iso)}\n"
                    f"**Total Downtime:** `{dur_str}` ({int(round(dt_sec))}s)\n\n"
                    f"{next_action}",
                    0x38BDF8,
                )

        if mode == "primary":
            with STATE_LOCK:
                RT["healthy_since_mono"] = None
            if reasons:
                with STATE_LOCK:
                    if not RT["first_fail_utc"]:
                        RT["first_fail_utc"] = now_utc_iso
                        RT["first_fail_mono"] = now
                    RT["fail_streak"] += 1
                    streak = RT["fail_streak"]
                reason_str = "; ".join(reasons)
                log.warning("Primary (%s) unhealthy (%d/%d): %s", PRIMARY_CLIENT, streak, FAIL_THRESHOLD, reason_str)
                if streak >= FAIL_THRESHOLD:
                    if switch_voter_conf("backup"):
                        with STATE_LOCK:
                            outage_start = RT["first_fail_utc"] or now_utc_iso
                            outage_mono = RT["first_fail_mono"] if RT["first_fail_mono"] is not None else now
                            RT["sdr_online"] = False
                            RT["outage_started_utc"] = outage_start
                            RT["outage_started_mono"] = outage_mono
                            RT["failover_started_utc"] = now_utc_iso
                            RT["failover_started_mono"] = now
                            RT["override"] = "auto"
                            RT["last_switch_mono"] = time.monotonic()
                            RT["last_switch_at"] = now_utc_iso
                            RT["last_switch_by"] = "watchdog:failover"
                            RT["last_reason"] = reason_str
                            RT["fail_streak"] = 0
                            cur_auto_fb = RT["auto_failback"]
                        save_persisted_state()
                        fb_note = (
                            f"Will auto-failback after {format_duration(FAILBACK_HEALTHY_SEC)} of continuous health when idle."
                            if cur_auto_fb
                            else "Auto-failback is **OFF** — will stay on hardware RTCM until switched back manually."
                        )
                        log.error(
                            "FAILOVER %s -> %s triggered at %s (unhealthy since %s). Reason: %s",
                            PRIMARY_CLIENT,
                            BACKUP_CLIENT,
                            fmt_local_and_utc(now_utc_iso),
                            fmt_local_and_utc(outage_start),
                            reason_str,
                        )
                        send_discord(
                            f"⚠️ Voter Failover: {PRIMARY_CLIENT} → {BACKUP_CLIENT}",
                            f"**{PRIMARY_CLIENT} (sdr-voter)** failed {FAIL_THRESHOLD} consecutive health checks and was automatically failed over to hardware RTCM **{BACKUP_CLIENT}**.\n\n"
                            f"**Offline Since:** {fmt_local_and_utc(outage_start)}\n"
                            f"**Reason:** {reason_str}\n\n"
                            f"{fb_note}",
                            0xEF4444,
                        )
            else:
                with STATE_LOCK:
                    if RT["fail_streak"] > 0:
                        log.info("Primary (%s) health recovered (resetting fail streak from %d).", PRIMARY_CLIENT, RT["fail_streak"])
                    RT["fail_streak"] = 0

        elif mode == "backup":
            with STATE_LOCK:
                if not sdr_core_reasons:
                    RT["fail_streak"] = 0
                cur_override = RT["override"]
                cur_auto_fb = RT["auto_failback"]
                hs = RT["healthy_since_mono"]

            if cur_override == "manual_backup":
                if hs is not None:
                    with STATE_LOCK:
                        RT["healthy_since_mono"] = None
            elif not cur_auto_fb:
                if hs is not None:
                    with STATE_LOCK:
                        RT["healthy_since_mono"] = None
            elif reasons:
                if hs is not None:
                    log.info("Primary (%s) health check failed while on backup (%s); resetting failback timer.", PRIMARY_CLIENT, "; ".join(reasons))
                    with STATE_LOCK:
                        RT["healthy_since_mono"] = None
            else:
                if hs is None:
                    with STATE_LOCK:
                        RT["healthy_since_mono"] = now
                    log.info("Primary (%s) looks healthy; starting %ds failback soak timer.", PRIMARY_CLIENT, int(FAILBACK_HEALTHY_SEC))
                elif (now - hs) >= FAILBACK_HEALTHY_SEC:
                    sdr_idle = not bool((state.get("latest") or {}).get("squelch_open"))
                    _, rssi_map, ast_ok = query_asterisk_voter_display()
                    backup_idle = (not ast_ok) or (rssi_map.get(BACKUP_CLIENT, 0) == 0)
                    if sdr_idle and backup_idle:
                        if switch_voter_conf("primary"):
                            soak = int(now - hs)
                            with STATE_LOCK:
                                backup_dur = elapsed_since_iso_or_mono(RT["failover_started_utc"], RT["failover_started_mono"])
                                last_dt = int(RT["last_downtime_sec"] or 0)
                                RT["override"] = "auto"
                                RT["last_switch_mono"] = time.monotonic()
                                RT["last_switch_at"] = now_utc_iso
                                RT["last_switch_by"] = "watchdog:failback"
                                RT["last_reason"] = f"Auto-failback after {soak}s soak (SDR downtime {format_duration(last_dt)})" if last_dt > 0 else f"Auto-failback after {soak}s continuous health"
                                RT["healthy_since_mono"] = None
                                RT["failover_started_utc"] = ""
                                RT["failover_started_mono"] = None
                            save_persisted_state()
                            dt_lines = ""
                            if last_dt > 0:
                                dt_lines += f"**SDR Offline Downtime:** `{format_duration(last_dt)}`\n"
                            if backup_dur > 0:
                                dt_lines += f"**Total Time on {BACKUP_CLIENT}:** `{format_duration(backup_dur)}`\n"
                            log.info(
                                "AUTO-FAILBACK %s -> %s complete (soak=%ds, sdr_downtime=%s, time_on_backup=%s)",
                                BACKUP_CLIENT,
                                PRIMARY_CLIENT,
                                soak,
                                format_duration(last_dt),
                                format_duration(backup_dur),
                            )
                            send_discord(
                                f"✅ Voter Auto-Failback: {BACKUP_CLIENT} → {PRIMARY_CLIENT}",
                                f"**{PRIMARY_CLIENT} (sdr-voter)** remained continuously healthy for **{format_duration(soak)}** and the channel is idle. Automatically switched back from **{BACKUP_CLIENT}** to **{PRIMARY_CLIENT}**.\n\n{dt_lines}",
                                0x22C55E,
                            )
                    else:
                        log.info("Primary (%s) passed failback soak; waiting for channel idle before switching.", PRIMARY_CLIENT)
        else:
            log.warning("Unexpected voter.conf state (%s) for %s/%s; skipping automatic action.", mode, PRIMARY_CLIENT, BACKUP_CLIENT)

        time.sleep(POLL_INTERVAL_SEC)

    if ctrl_srv is not None:
        ctrl_srv.shutdown()


if __name__ == "__main__":
    main()
