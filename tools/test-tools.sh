#!/usr/bin/env bash
# Tests for crossposter-watch.sh and crossposter-backup.sh with a stub
# docker and curl (nothing real is touched). Run: bash tools/test-tools.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
fail=0
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fail=1; fi; }

cat > "$tmp/bin/docker" <<'STUB'
#!/usr/bin/env bash
case "$1" in
inspect) [ "$HEALTH" = missing ] && exit 1; echo "$HEALTH" ;;
logs) printf '%b' "$LOGS" ;;
cp) [ "$CP_FAIL" = 1 ] && exit 1
    d=$(mktemp -d); echo '{"version":1}' > "$d/state.json"; tar -cf - -C "$d" state.json; rm -rf "$d" ;;
esac
STUB
cat > "$tmp/bin/curl" <<'STUB'
#!/usr/bin/env bash
for a; do last="$a"; prev2="$prev"; prev="$a"; done
echo "$prev2" >> "$SENT"
STUB
chmod +x "$tmp/bin/docker" "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH" NTFY_URL=https://ntfy.test NTFY_TOPIC=t STATE_DIR="$tmp" SENT="$tmp/sent" CP_FAIL=0
watch() { HEALTH="$1" LOGS="$2" bash "$here/crossposter-watch.sh"; }
sent() { [ -f "$SENT" ] && wc -l < "$SENT" | tr -d ' ' || echo 0; }

watch "running healthy" 'level=INFO msg=ok\n'
check "healthy: nothing sent" '[ "$(sent)" = 0 ]'
watch "running unhealthy" ''
check "unhealthy: alert" '[ "$(sent)" = 1 ] && grep -q "container running unhealthy" "$SENT"'
watch "running unhealthy" ''
check "still unhealthy: no repeat within 6 h" '[ "$(sent)" = 1 ]'
REPEAT_SECONDS=0 HEALTH="running unhealthy" LOGS='' bash "$here/crossposter-watch.sh"
check "repeat after REPEAT_SECONDS" '[ "$(sent)" = 2 ]'
watch "running healthy" ''
check "recovery: one message" '[ "$(sent)" = 3 ] && tail -1 "$SENT" | grep -q recovered'
watch "running healthy" ''
check "healthy again: quiet" '[ "$(sent)" = 3 ]'
watch "running healthy" 'level=ERROR msg="giving up on post"\nlevel=INFO\nlevel=ERROR msg=x\n'
check "error lines: alert with count" '[ "$(sent)" = 4 ] && tail -1 "$SENT" | grep -q "^2 error line"'
watch missing ''
check "missing container: no repeat while the problem lasts" '[ "$(sent)" = 4 ]'
rm -f "$tmp/crossposter-watch.state"
watch missing ''
check "missing container: alert" 'tail -1 "$SENT" | grep -q "container missing"'

export BACKUP_DIR="$tmp/backups" KEEP=3
for i in 1 2 3 4 5; do bash "$here/crossposter-backup.sh" >/dev/null; sleep 1; done
check "backup keeps KEEP copies" '[ "$(ls "$BACKUP_DIR" | wc -l | tr -d " ")" = 3 ]'
check "backup holds state.json, mode 600" 'f=$(ls -1t "$BACKUP_DIR"/*.tar | head -1); tar -xOf "$f" state.json | grep -q version && [ "$(stat -c %a "$f" 2>/dev/null || stat -f %Lp "$f")" = 600 ]'
CP_FAIL=1 bash "$here/crossposter-backup.sh" >/dev/null 2>&1
rc=$?
check "failed copy: non-zero exit, nothing left behind" '[ $rc -ne 0 ] && [ "$(ls "$BACKUP_DIR" | wc -l | tr -d " ")" = 3 ]'
exit $fail
