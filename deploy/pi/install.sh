#!/bin/sh
# Installs ptm's systemd user units and its backup script on the computer that hosts ptm.
# Running services are left alone: `make deploy` restarts them.
set -eu
cd "$(dirname "$0")"

conf="$HOME/.config/ptm/server.env"
units="$HOME/.config/systemd/user"
if [ ! -e "$conf" ]; then
	mkdir -p "$(dirname "$conf")"
	install -m 600 server.env.example "$conf"
fi
for v in PTM_LISTEN_HOST PTM_PUBLIC_URL; do
	if ! grep -q "^$v=." "$conf"; then
		echo "Set $v in $conf, then run this again." >&2
		exit 1
	fi
done

mkdir -p "$units" "$HOME/.local/bin"
install -m 755 ptm-backup.py "$HOME/.local/bin/ptm-backup.py"
install -m 644 ptm-mcp.service ptm-web.service ptm-backup.service ptm-backup.timer "$units/"
systemctl --user daemon-reload
systemctl --user enable ptm-mcp.service ptm-web.service ptm-backup.timer
systemctl --user start ptm-backup.timer
echo "Installed the ptm units in $units. Start or restart the services with: make deploy"
