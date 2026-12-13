#!/usr/bin/env bash
# Usage: race-repro.sh <image> [seconds]
# Exit 0 = binary survived concurrent API hammering; 1 = died (race hit);
# exit 2 = harness itself failed (container never became ready).
set -u
IMAGE="${1:?image required}"
SECS="${2:-60}"
PORT="${PORT:-11985}"
NAME="go2rtc-repro-$$"
PIDS=""
cleanup() {
  [ -n "$PIDS" ] && kill $PIDS 2>/dev/null
  docker rm -f "$NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT
docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --rm --name "$NAME" -p "127.0.0.1:${PORT}:1984" "$IMAGE" >/dev/null \
  || { echo "HARNESS-FAIL: docker run failed for $IMAGE"; exit 2; }
base="http://127.0.0.1:${PORT}"
ready=0
for _ in $(seq 1 40); do
  curl -sf -o /dev/null --max-time 2 "$base/api" && { ready=1; break; }
  sleep 0.5
done
[ "$ready" = 1 ] || { echo "HARNESS-FAIL: $IMAGE never answered /api on :$PORT"; docker logs "$NAME" 2>&1 | tail -5; exit 2; }
curl -s -o /dev/null --max-time 3 -X PUT "$base/api/streams?name=probe&src=rtsp://127.0.0.1:9/x"
( while :; do curl -s -o /dev/null --max-time 2 -X DELETE "$base/api/streams?src=probe"; done ) & P1=$!
( while :; do
    curl -s -o /dev/null --max-time 2 -X PUT "$base/api/streams?name=probe&src=rtsp://127.0.0.1:9/x"
    curl -s -o /dev/null --max-time 2 -X DELETE "$base/api/streams?src=probe"
  done ) & P2=$!
( while :; do curl -s -o /dev/null --max-time 2 "$base/api"; done ) & P3=$!
( while :; do curl -s -o /dev/null --max-time 2 "$base/api"; done ) & P4=$!
PIDS="$P1 $P2 $P3 $P4"
deadline=$(( $(date +%s) + SECS ))
fails=0
while [ "$(date +%s)" -lt "$deadline" ]; do
  if curl -sf -o /dev/null --max-time 2 "$base/api"; then fails=0; else
    fails=$((fails+1))
    if [ "$fails" -ge 3 ]; then
      echo "DIED after $((SECS - (deadline - $(date +%s))))s (image=$IMAGE)"
      docker logs "$NAME" 2>&1 | grep -a -m1 "fatal error" || true
      exit 1
    fi
  fi
  sleep 0.5
done
echo "SURVIVED ${SECS}s (image=$IMAGE)"
exit 0
