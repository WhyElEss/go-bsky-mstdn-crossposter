#!/usr/bin/env bash
# Copies state.json out of the running crossposter (docker cp works on the
# scratch image) into BACKUP_DIR, mode 600, keeping the newest KEEP copies.
# session.json is not copied: it holds tokens and is remade from the app
# password. Cron, daily:
#   20 4 * * * /bin/bash ~/cron-tasks/crossposter-backup.sh
set -euo pipefail

CONTAINER="${CONTAINER:-go-bsky-mstdn-crossposter}"
BACKUP_DIR="${BACKUP_DIR:-$HOME/crossposter-backups}"
KEEP="${KEEP:-10}"
DOCKER_BIN="${DOCKER_BIN:-docker}"

umask 077
mkdir -p "$BACKUP_DIR"
out="$BACKUP_DIR/state_$(date +%Y-%m-%d_%H-%M-%S).tar"
if ! $DOCKER_BIN cp "$CONTAINER:/data/state.json" - > "$out.part"; then
    rm -f "$out.part"
    echo "backup failed: docker cp" >&2
    exit 1
fi
# docker cp - writes a tar holding state.json; refuse an empty or broken one.
if ! tar -tf "$out.part" 2>/dev/null | grep -qx 'state.json'; then
    rm -f "$out.part"
    echo "backup failed: no state.json in the copy" >&2
    exit 1
fi
mv "$out.part" "$out"
ls -1t "$BACKUP_DIR"/state_*.tar | tail -n +"$((KEEP + 1))" | xargs -r rm -f
echo "backup ok: $out"
