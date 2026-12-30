#!/bin/sh
# Builds the server and installs it as a systemd service. Safe to run again to update.
set -eu
[ "$(id -u)" = 0 ] || { echo "Run it with sudo: sudo ./install.sh" >&2; exit 1; }
command -v systemctl >/dev/null || { echo "This script needs a Linux system with systemd." >&2; exit 1; }
NODE=${NODE:-$(command -v node || true)}
[ -n "$NODE" ] || { echo "Node.js 22 or newer was not found. Install it, or run: sudo NODE=/path/to/node ./install.sh" >&2; exit 1; }
NODE=$(readlink -f "$NODE")
case $NODE in /home/*|/root/*) echo "Node.js is at $NODE, which the sandboxed service cannot read. Install Node.js system-wide." >&2; exit 1;; esac
"$NODE" -e 'process.exit(+process.versions.node.split(".")[0] >= 22 ? 0 : 1)' || { echo "Node.js 22 or newer is required." >&2; exit 1; }

cd "$(dirname "$0")"
PATH=$(dirname "$NODE"):$PATH
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cp -r src package.json package-lock.json tsconfig.json LICENSE "$WORK"
(cd "$WORK" && npm ci --ignore-scripts --no-fund --no-audit && npm run build && npm prune --omit=dev --ignore-scripts --no-fund --no-audit)

rm -rf /opt/icloud-mcp
install -d -m 755 /opt/icloud-mcp
cp -r "$WORK/dist" "$WORK/node_modules" "$WORK/package.json" "$WORK/LICENSE" /opt/icloud-mcp
chown -R root:root /opt/icloud-mcp
chmod -R a+rX,go-w /opt/icloud-mcp
install -d -m 700 /etc/icloud-mcp

printf '#!/bin/sh\n[ "$(id -u)" = 0 ] || exec sudo "$0" "$@"\nexec "%s" /opt/icloud-mcp/dist/setup.js\n' "$NODE" > /usr/local/sbin/icloud-mcp-setup
chmod 755 /usr/local/sbin/icloud-mcp-setup
sed "s|@NODE@|$NODE|" deploy/icloud-mcp.service > /etc/systemd/system/icloud-mcp.service
systemctl daemon-reload
systemctl enable icloud-mcp.service
if [ -f /etc/icloud-mcp/config.json ]; then
  systemctl restart icloud-mcp.service
  echo "Updated and restarted."
else
  echo "Installed. Next, run: sudo icloud-mcp-setup"
fi
