#!/usr/bin/env bash
# Alerts through ntfy when the crossposter container is not healthy or has
# logged errors. Run from cron every 5 minutes on the machine that runs it:
#   */5 * * * * NTFY_URL=https://ntfy-me.com NTFY_TOPIC=<topic> /bin/bash ~/cron-tasks/crossposter-watch.sh
# Sends on the change into a problem, then at most every REPEAT_SECONDS
# while it lasts, and once on recovery. Only a short reason is sent.
set -u

CONTAINER="${CONTAINER:-go-bsky-mstdn-crossposter}"
STATE_DIR="${STATE_DIR:-$HOME/cron-tasks}"
REPEAT_SECONDS="${REPEAT_SECONDS:-21600}"
SINCE="${SINCE:-5m}"
DOCKER_BIN="${DOCKER_BIN:-docker}"
STATE="$STATE_DIR/crossposter-watch.state"

: "${NTFY_URL:?set NTFY_URL}"
: "${NTFY_TOPIC:?set NTFY_TOPIC}"

notify() {
    curl -fsS -m 20 -H "Title: crossposter" -d "$1" "$NTFY_URL/$NTFY_TOPIC" >/dev/null
}

problem=""
health=$($DOCKER_BIN inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$CONTAINER" 2>/dev/null) || health="missing"
case "$health" in
    "running healthy" | "running starting") ;;
    *) problem="container $health" ;;
esac
if [ -z "$problem" ]; then
    errors=$($DOCKER_BIN logs --since "$SINCE" "$CONTAINER" 2>&1 | grep -c 'level=ERROR')
    [ "$errors" -gt 0 ] && problem="$errors error line(s) in the last $SINCE"
fi

now=$(date +%s)
last_problem=""
last_sent=0
[ -f "$STATE" ] && read -r last_sent last_problem < "$STATE"

if [ -z "$problem" ]; then
    if [ -n "$last_problem" ]; then
        notify "recovered" && echo "0" > "$STATE"
    fi
    exit 0
fi

if [ -z "$last_problem" ] || [ $((now - last_sent)) -ge "$REPEAT_SECONDS" ]; then
    notify "$problem" && echo "$now $problem" > "$STATE"
fi
exit 0
