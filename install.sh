#!/bin/sh
# Installs or updates icloud-mcp as a systemd service.
#   sudo sh install.sh              download the latest release
#   sudo sh install.sh ./icloud-mcp use a program you built yourself
set -eu
REPO=https://github.com/Vantom-R/icloud-mcp
BIN=/usr/local/bin/icloud-mcp
UNIT=/etc/systemd/system/icloud-mcp.service

[ "$(id -u)" = 0 ] || { echo "Run it with sudo: sudo sh install.sh" >&2; exit 1; }
command -v systemctl >/dev/null || { echo "This needs a Linux system with systemd." >&2; exit 1; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
if [ $# -gt 0 ]; then
  cp "$1" "$WORK/icloud-mcp"
else
  case $(uname -m) in
    x86_64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    *) echo "There is no ready program for $(uname -m). Build it with Go, then run: sudo sh install.sh ./icloud-mcp" >&2; exit 1 ;;
  esac
  FILE=icloud-mcp-linux-$ARCH
  echo "Downloading $FILE..."
  for f in "$FILE" SHA256SUMS; do
    curl -fsSL --proto '=https' -o "$WORK/$f" "$REPO/releases/latest/download/$f"
  done
  (cd "$WORK" && grep " $FILE\$" SHA256SUMS | sha256sum -c -) || { echo "The download is damaged. Nothing was installed." >&2; exit 1; }
  mv "$WORK/$FILE" "$WORK/icloud-mcp"
fi
chmod 755 "$WORK/icloud-mcp"
"$WORK/icloud-mcp" version

# Rename into place, so the running service never sees half a file.
install -m 755 "$WORK/icloud-mcp" "$BIN.new"
mv "$BIN.new" "$BIN"
install -d -m 700 /etc/icloud-mcp

cat > "$UNIT" <<'UNIT_END'
[Unit]
Description=iCloud Mail MCP server
After=network-online.target
Wants=network-online.target
ConditionPathExists=/etc/icloud-mcp/config.json

[Service]
ExecStart=/usr/local/bin/icloud-mcp serve
Environment=GOMEMLIMIT=200MiB
Restart=always
RestartSec=5
MemoryMax=400M
DynamicUser=yes
StateDirectory=icloud-mcp
StateDirectoryMode=0700
LoadCredential=config:/etc/icloud-mcp/config.json
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectClock=yes
ProtectHostname=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
CapabilityBoundingSet=
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM

[Install]
WantedBy=multi-user.target
UNIT_END
systemctl daemon-reload
systemctl enable icloud-mcp.service

# Left over from the first version, which ran on Node.js.
rm -rf /opt/icloud-mcp /usr/local/sbin/icloud-mcp-setup

if [ -f /etc/icloud-mcp/config.json ]; then
  systemctl restart icloud-mcp.service
  echo "Updated and restarted."
else
  echo "Installed. Next, run: sudo icloud-mcp setup"
fi
