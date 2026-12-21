#!/usr/bin/env bash
set -euo pipefail

# Interactive installer for sdr-voter-watchdog on an AllStarLink (ASL3 / Asterisk) host.
# Enumerates /etc/asterisk/voter.conf, optionally adds a new sdr-voter client entry when
# none is present, installs sdr-voter-watchdog.service, and prints pairing details for the
# sdr-voter Web UI.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VOTER_CONF="${VOTER_CONF:-/etc/asterisk/voter.conf}"
ENV_FILE="/etc/sdr-voter-watchdog.env"
BIN_DEST="/usr/local/bin/sdr-voter-watchdog.py"
UNIT_DEST="/etc/systemd/system/sdr-voter-watchdog.service"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "ERROR: Please run as root (e.g. sudo $0)." >&2
  exit 1
fi

for cmd in python3 systemctl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "ERROR: Required tool '$cmd' not found." >&2
    exit 1
  fi
done

if [[ ! -f "${SCRIPT_DIR}/sdr-voter-watchdog.py" || ! -f "${SCRIPT_DIR}/sdr-voter-watchdog.service" ]]; then
  echo "ERROR: Expected sdr-voter-watchdog.py and sdr-voter-watchdog.service next to $0." >&2
  exit 1
fi

if [[ ! -f "$VOTER_CONF" ]]; then
  echo "ERROR: Asterisk voter config not found at $VOTER_CONF." >&2
  echo "Set VOTER_CONF=/path/to/voter.conf if your Asterisk config lives elsewhere." >&2
  exit 1
fi

echo "======================================================================"
echo "  sdr-voter-watchdog Installer for AllStarLink (chan_voter)"
echo "======================================================================"
echo "Inspecting: $VOTER_CONF"
echo

# Step 1: Enumerate voter.conf stanzas, port, and clients via Python (passwords never printed)
ENUM_JSON="$(python3 - "$VOTER_CONF" <<'PYEOF'
import json, re, sys

path = sys.argv[1]
DIRECTIVES = {
    "port", "buflen", "utos", "streams", "hostdeemp", "plfilter", "txctcss",
    "txctcsslevel", "txtoctype", "thresholds", "linger", "gtxgain", "mixminus",
    "master", "password", "linger_time", "voter_type",
}
voter_port = 1667
stanzas = {}
order = []
section = ""
line_pat = re.compile(r"^\s*(;?)\s*([A-Za-z0-9_-]+)\s*=\s*(.*)$")

with open(path, "r", encoding="utf-8") as f:
    for raw in f:
        s = raw.strip()
        if not s:
            continue
        if s.startswith("[") and s.endswith("]"):
            section = s[1:-1].strip()
            if section.lower() != "general" and section not in stanzas:
                stanzas[section] = []
                order.append(section)
            continue
        m = line_pat.match(raw)
        if not m:
            continue
        commented = (m.group(1) == ";")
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
        if not section or key.lower() in DIRECTIVES or not val:
            continue
        flags = [tok.strip().lower() for tok in val.split(",")[1:]]
        if not any(c["name"] == key for c in stanzas[section]):
            stanzas[section].append({
                "name": key,
                "enabled": not commented,
                "transmit": "transmit" in flags,
            })

print(json.dumps({"voter_port": voter_port, "order": order, "stanzas": stanzas}))
PYEOF
)"

VOTER_PORT="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["voter_port"])' "$ENUM_JSON")"
STANZA_COUNT="$(python3 -c 'import json,sys; print(len(json.loads(sys.argv[1])["order"]))' "$ENUM_JSON")"

if [[ "$STANZA_COUNT" -eq 0 ]]; then
  echo "ERROR: No AllStarLink node stanzas (e.g. [50000]) found in $VOTER_CONF." >&2
  exit 1
fi

if [[ "$STANZA_COUNT" -eq 1 ]]; then
  VOTER_INSTANCE="$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])["order"][0])' "$ENUM_JSON")"
  echo "Detected AllStarLink voter stanza: [$VOTER_INSTANCE] (UDP port $VOTER_PORT)"
else
  echo "Detected AllStarLink voter stanzas (UDP port $VOTER_PORT):"
  python3 -c 'import json,sys
d = json.loads(sys.argv[1])
for i, st in enumerate(d["order"], 1):
    print(f"  {i}) [{st}] ({len(d[\"stanzas\"][st])} client(s))")' "$ENUM_JSON"
  read -r -p "Select stanza number [1]: " st_choice
  st_choice="${st_choice:-1}"
  VOTER_INSTANCE="$(python3 -c 'import json,sys
d = json.loads(sys.argv[1])
idx = int(sys.argv[2]) - 1
if idx < 0 or idx >= len(d["order"]): sys.exit(1)
print(d["order"][idx])' "$ENUM_JSON" "$st_choice")"
fi

echo
echo "Enumerated voter clients in [$VOTER_INSTANCE]:"
python3 -c 'import json,sys
d = json.loads(sys.argv[1])
clients = d["stanzas"][sys.argv[2]]
if not clients:
    print("  (none found)")
for i, c in enumerate(clients, 1):
    st = "ACTIVE" if c["enabled"] else "DISABLED"
    tx = ", transmit" if c["transmit"] else ""
    print(f"  {i}) {c[\"name\"]}  [{st}{tx}]")' "$ENUM_JSON" "$VOTER_INSTANCE"
echo

CLIENT_COUNT="$(python3 -c 'import json,sys; print(len(json.loads(sys.argv[1])["stanzas"][sys.argv[2]]))' "$ENUM_JSON" "$VOTER_INSTANCE")"

if [[ "$CLIENT_COUNT" -eq 0 ]]; then
  echo "ERROR: No existing hardware RTCM / backup voter client found in [$VOTER_INSTANCE]." >&2
  echo "Add your backup hardware RTCM client in $VOTER_CONF first, then re-run this installer." >&2
  exit 1
fi

# Step 2: Pick Backup Hardware RTCM client
DEFAULT_BKP_IDX="$(python3 -c 'import json,sys
clients = json.loads(sys.argv[1])["stanzas"][sys.argv[2]]
for i, c in enumerate(clients, 1):
    if not c["transmit"]:
        print(i); sys.exit(0)
print(1)' "$ENUM_JSON" "$VOTER_INSTANCE")"

read -r -p "Select BACKUP Hardware RTCM client number [${DEFAULT_BKP_IDX}]: " bkp_choice
bkp_choice="${bkp_choice:-$DEFAULT_BKP_IDX}"
BACKUP_CLIENT="$(python3 -c 'import json,sys
clients = json.loads(sys.argv[1])["stanzas"][sys.argv[2]]
idx = int(sys.argv[3]) - 1
if idx < 0 or idx >= len(clients): sys.exit(1)
print(clients[idx]["name"])' "$ENUM_JSON" "$VOTER_INSTANCE" "$bkp_choice")"
echo "Selected Backup Hardware RTCM: $BACKUP_CLIENT"
echo

# Step 3: Pick Primary sdr-voter client OR add a new client to voter.conf
REMAINING_JSON="$(python3 -c 'import json,sys
clients = json.loads(sys.argv[1])["stanzas"][sys.argv[2]]
bkp = sys.argv[3]
rem = [c for c in clients if c["name"] != bkp and not c["transmit"]]
print(json.dumps(rem))' "$ENUM_JSON" "$VOTER_INSTANCE" "$BACKUP_CLIENT")"
REMAINING_COUNT="$(python3 -c 'import json,sys; print(len(json.loads(sys.argv[1])))' "$REMAINING_JSON")"

ADDED_NEW_VOTER="false"
NEW_VOTER_PASS=""
PRIMARY_CLIENT=""

if [[ "$REMAINING_COUNT" -eq 0 ]]; then
  echo "No separate sdr-voter client was found in [$VOTER_INSTANCE] of $VOTER_CONF."
  read -r -p "Add a new sdr-voter client entry to $VOTER_CONF now? [Y/n]: " add_yn
  add_yn="${add_yn:-Y}"
  if [[ ! "$add_yn" =~ ^[Yy]$ ]]; then
    echo "Aborted: watchdog requires both a primary (sdr-voter) and backup (RTCM) client in $VOTER_CONF."
    exit 1
  fi
  ADD_NEW_CLIENT="true"
else
  echo "Select PRIMARY sdr-voter client:"
  python3 -c 'import json,sys
rem = json.loads(sys.argv[1])
for i, c in enumerate(rem, 1):
    st = "ACTIVE" if c["enabled"] else "DISABLED"
    print(f"  {i}) {c[\"name\"]}  [{st}]")
print(f"  {len(rem)+1}) + Add a NEW sdr-voter client to voter.conf")' "$REMAINING_JSON"
  read -r -p "Choice [1]: " pri_choice
  pri_choice="${pri_choice:-1}"
  if [[ "$pri_choice" -eq $((REMAINING_COUNT + 1)) ]]; then
    ADD_NEW_CLIENT="true"
  else
    ADD_NEW_CLIENT="false"
    PRIMARY_CLIENT="$(python3 -c 'import json,sys
rem = json.loads(sys.argv[1])
idx = int(sys.argv[2]) - 1
if idx < 0 or idx >= len(rem): sys.exit(1)
print(rem[idx]["name"])' "$REMAINING_JSON" "$pri_choice")"
  fi
fi

if [[ "${ADD_NEW_CLIENT:-false}" == "true" ]]; then
  DEFAULT_NEW_NAME="${BACKUP_CLIENT}_sdr"
  while true; do
    read -r -p "New sdr-voter client name [${DEFAULT_NEW_NAME}]: " PRIMARY_CLIENT
    PRIMARY_CLIENT="${PRIMARY_CLIENT:-$DEFAULT_NEW_NAME}"
    if [[ ! "$PRIMARY_CLIENT" =~ ^[A-Za-z0-9_-]{2,32}$ ]]; then
      echo "  Use 2-32 letters, digits, '_' or '-'."
      continue
    fi
    EXISTS="$(python3 -c 'import json,sys
clients = json.loads(sys.argv[1])["stanzas"][sys.argv[2]]
print("yes" if any(c["name"].lower() == sys.argv[3].lower() for c in clients) else "no")' "$ENUM_JSON" "$VOTER_INSTANCE" "$PRIMARY_CLIENT")"
    if [[ "$EXISTS" == "yes" ]]; then
      echo "  Client '$PRIMARY_CLIENT' already exists in [$VOTER_INSTANCE]. Pick a different name."
      continue
    fi
    break
  done

  GEN_PASS="$(python3 -c 'import secrets, string; alpha = string.ascii_letters + string.digits; print("".join(secrets.choice(alpha) for _ in range(16)))')"
  read -r -p "Client password for '$PRIMARY_CLIENT' [Enter for random]: " CUSTOM_PASS
  NEW_VOTER_PASS="${CUSTOM_PASS:-$GEN_PASS}"

  read -r -p "Enable '$PRIMARY_CLIENT' immediately (disabling '$BACKUP_CLIENT')? [y/N - recommended N until paired]: " enable_now
  enable_now="${enable_now:-N}"
  ENABLE_NEW="false"
  if [[ "$enable_now" =~ ^[Yy]$ ]]; then
    ENABLE_NEW="true"
  fi

  BACKUP_COPY="${VOTER_CONF}.pre-watchdog.bak"
  if [[ ! -f "$BACKUP_COPY" ]]; then
    cp -a "$VOTER_CONF" "$BACKUP_COPY"
    echo "Saved backup of voter.conf to $BACKUP_COPY"
  fi

  python3 - "$VOTER_CONF" "$VOTER_INSTANCE" "$PRIMARY_CLIENT" "$NEW_VOTER_PASS" "$BACKUP_CLIENT" "$ENABLE_NEW" <<'PYEOF'
import os, re, sys

path, instance, new_client, new_pass, bkp_client, enable_new = sys.argv[1:7]
enable_flag = (enable_new == "true")

st = os.stat(path)
with open(path, "r", encoding="utf-8") as f:
    lines = f.readlines()

bkp_pat = re.compile(rf"^(\s*)(;?)(\s*{re.escape(bkp_client)}\s*=.*)$")
in_stanza = False
inserted = False
out = []

for line in lines:
    stripped = line.strip()
    if stripped.startswith("[") and stripped.endswith("]"):
        if in_stanza and not inserted:
            prefix = "" if enable_flag else ";"
            out.append(f"{prefix}{new_client} = {new_pass}\n")
            inserted = True
        in_stanza = (stripped[1:-1].strip() == instance)
        out.append(line)
        continue
    if in_stanza:
        m = bkp_pat.match(line)
        if m:
            if enable_flag:
                out.append(f"{m.group(1)};{m.group(3).lstrip()}\n")
            else:
                out.append(line)
            prefix = "" if enable_flag else ";"
            out.append(f"{m.group(1)}{prefix}{new_client} = {new_pass}\n")
            inserted = True
            continue
    out.append(line)

if in_stanza and not inserted:
    prefix = "" if enable_flag else ";"
    out.append(f"{prefix}{new_client} = {new_pass}\n")
    inserted = True

if not inserted:
    sys.stderr.write(f"ERROR: Could not insert {new_client} into [{instance}]\n")
    sys.exit(1)

tmp = path + ".install.tmp"
with open(tmp, "w", encoding="utf-8") as f:
    f.writelines(out)
    f.flush()
    os.fsync(f.fileno())
os.chmod(tmp, st.st_mode & 0o7777)
os.chown(tmp, st.st_uid, st.st_gid)
os.replace(tmp, path)
PYEOF

  ADDED_NEW_VOTER="true"
  echo "Added '$PRIMARY_CLIENT' to [$VOTER_INSTANCE] in $VOTER_CONF ($( [[ "$ENABLE_NEW" == "true" ]] && echo "ACTIVE" || echo "commented out until paired" ))."
  if command -v asterisk >/dev/null 2>&1; then
    asterisk -rx "module reload chan_voter.so" || true
  fi
fi

echo
echo "Selected Primary SDR Voter:    $PRIMARY_CLIENT"
echo "Selected Backup Hardware RTCM: $BACKUP_CLIENT"
echo

# Step 4: Watchdog network, Discord & security configuration
read -r -p "sdr-voter host IP or hostname (e.g. 192.168.1.50): " SDR_HOST
while [[ -z "${SDR_HOST// }" ]]; do
  read -r -p "sdr-voter host IP or hostname is required: " SDR_HOST
done
read -r -p "sdr-voter Web UI port [8888]: " SDR_PORT
SDR_PORT="${SDR_PORT:-8888}"
SDR_STATE_URL="http://${SDR_HOST}:${SDR_PORT}/api/public/state"

read -r -p "Watchdog Control API port [8889]: " CTRL_PORT
CTRL_PORT="${CTRL_PORT:-8889}"
CONTROL_LISTEN="0.0.0.0:${CTRL_PORT}"

DEFAULT_ALLOW="127.0.0.1,::1,${SDR_HOST}"
read -r -p "Allowed client IPs for Control API [${DEFAULT_ALLOW}] (comma-separated): " CONTROL_ALLOW_IPS
CONTROL_ALLOW_IPS="${CONTROL_ALLOW_IPS:-$DEFAULT_ALLOW}"

read -r -p "Enable automatic failback to SDR after 5 min healthy when idle? [Y/n]: " fb_yn
fb_yn="${fb_yn:-Y}"
AUTO_FAILBACK="true"
if [[ ! "$fb_yn" =~ ^[Yy]$ ]]; then
  AUTO_FAILBACK="false"
fi

read -r -p "Optional Discord Webhook URL (leave blank to skip): " DISCORD_WEBHOOK_URL

# Reuse existing CONTROL_API_KEY if present unless operator wants rotation
EXISTING_KEY=""
if [[ -f "$ENV_FILE" ]]; then
  EXISTING_KEY="$(grep -E '^CONTROL_API_KEY=' "$ENV_FILE" | head -n1 | cut -d= -f2- || true)"
fi
if [[ -n "$EXISTING_KEY" ]]; then
  read -r -p "Existing CONTROL_API_KEY found in $ENV_FILE. Keep existing key? [Y/n]: " keep_key
  keep_key="${keep_key:-Y}"
  if [[ "$keep_key" =~ ^[Yy]$ ]]; then
    CONTROL_API_KEY="$EXISTING_KEY"
  else
    CONTROL_API_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
  fi
else
  CONTROL_API_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
fi

# Step 5: Install binary, env file, and systemd service
install -m 0755 -o root -g root "${SCRIPT_DIR}/sdr-voter-watchdog.py" "$BIN_DEST"
install -m 0644 -o root -g root "${SCRIPT_DIR}/sdr-voter-watchdog.service" "$UNIT_DEST"

umask 077
cat > "$ENV_FILE" <<EOF
# Managed by install-watchdog.sh
SDR_STATE_URL=${SDR_STATE_URL}
VOTER_CONF=${VOTER_CONF}
VOTER_INSTANCE=${VOTER_INSTANCE}
PRIMARY_CLIENT=${PRIMARY_CLIENT}
BACKUP_CLIENT=${BACKUP_CLIENT}
POLL_INTERVAL_SEC=5
HTTP_TIMEOUT_SEC=2.5
FAIL_THRESHOLD=3
SWITCH_GRACE_SEC=20
FAILBACK_HEALTHY_SEC=300
STUCK_COR_SEC=240
AUTO_FAILBACK=${AUTO_FAILBACK}
DISCORD_WEBHOOK_URL=${DISCORD_WEBHOOK_URL}

CONTROL_LISTEN=${CONTROL_LISTEN}
CONTROL_API_KEY=${CONTROL_API_KEY}
CONTROL_ALLOW_IPS=${CONTROL_ALLOW_IPS}
EOF
chmod 0600 "$ENV_FILE"
chown root:root "$ENV_FILE"

systemctl daemon-reload
systemctl enable --now sdr-voter-watchdog.service

# Step 6: Optional scoped firewall rule for Control API port
if command -v firewall-cmd >/dev/null 2>&1 && systemctl is-active --quiet firewalld; then
  read -r -p "firewalld is active. Allow TCP/${CTRL_PORT} from allowed IP(s) only? [Y/n]: " fw_yn
  fw_yn="${fw_yn:-Y}"
  if [[ "$fw_yn" =~ ^[Yy]$ ]]; then
    ZONE="$(firewall-cmd --get-active-zones | head -n1 | awk '{print $1}')"
    ZONE="${ZONE:-public}"
    IFS=',' read -ra IPS <<< "$CONTROL_ALLOW_IPS"
    for ip in "${IPS[@]}"; do
      ip="$(echo "$ip" | xargs)"
      [[ -z "$ip" || "$ip" == "127.0.0.1" || "$ip" == "::1" ]] && continue
      if [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        firewall-cmd --zone="$ZONE" --permanent --add-rich-rule="rule family=\"ipv4\" source address=\"${ip}/32\" port protocol=\"tcp\" port=\"${CTRL_PORT}\" accept" >/dev/null
      fi
    done
    firewall-cmd --reload >/dev/null
    echo "Added scoped firewalld rule(s) in zone '$ZONE' for TCP/${CTRL_PORT}."
  fi
elif command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
  read -r -p "ufw is active. Allow TCP/${CTRL_PORT} from allowed IP(s) only? [Y/n]: " fw_yn
  fw_yn="${fw_yn:-Y}"
  if [[ "$fw_yn" =~ ^[Yy]$ ]]; then
    IFS=',' read -ra IPS <<< "$CONTROL_ALLOW_IPS"
    for ip in "${IPS[@]}"; do
      ip="$(echo "$ip" | xargs)"
      [[ -z "$ip" || "$ip" == "127.0.0.1" || "$ip" == "::1" ]] && continue
      ufw allow from "$ip" to any port "$CTRL_PORT" proto tcp >/dev/null
    done
    echo "Added scoped ufw rule(s) for TCP/${CTRL_PORT}."
  fi
fi

THIS_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
THIS_IP="${THIS_IP:-<this-asl-host-ip>}"

echo
echo "======================================================================"
echo "  sdr-voter-watchdog installed & running!"
echo "======================================================================"
echo "Service status: $(systemctl is-active sdr-voter-watchdog.service || true)"
echo
echo "Paste these into sdr-voter Web UI -> Tab 2 -> Section 3 (Watchdog Pairing):"
echo "  Watchdog Control URL : http://${THIS_IP}:${CTRL_PORT}"
echo "  Watchdog API Key     : ${CONTROL_API_KEY}"
echo
echo "Enumerated AllStarLink voter.conf details (auto-synced to sdr-voter on pair):"
echo "  Node Instance        : [${VOTER_INSTANCE}]"
echo "  Voter UDP Port       : ${VOTER_PORT}"
echo "  Primary SDR Client   : ${PRIMARY_CLIENT}"
echo "  Backup RTCM Client   : ${BACKUP_CLIENT}"
if [[ "$ADDED_NEW_VOTER" == "true" ]]; then
  echo
  echo "New voter client added to $VOTER_CONF:"
  echo "  Client Name          : ${PRIMARY_CLIENT}"
  echo "  Client Password      : ${NEW_VOTER_PASS}"
  echo "  (Enter this Client Password in sdr-voter Tab 2 -> Section 3; Host & Port auto-fill on pair.)"
fi
echo "======================================================================"
