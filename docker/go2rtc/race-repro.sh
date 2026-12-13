#!/usr/bin/env bash
# Usage: race-repro.sh <image> [seconds]
# Exit 0 = binary survived concurrent API hammering; 1 = died (race hit).
set -u
IMAGE="${1:?image required}"
SECS="${2:-60}"
NAME="go2rtc-repro-$$"
PORT=11985
cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup
docker run -d --rm --name "$NAME" -p "127.0.0.1:${PORT}:1984" "$IMAGE" >/dev/null
for _ in $(seq 1 40); do curl -sf -o /dev/null "http://127.0.0.1:${PORT}/api" && break; sleep 0.5; done
base="http://127.0.0.1:${PORT}"
curl -s -o /dev/null -X PUT "$base/api/streams?name=probe&src=rtsp://127.0.0.1:9/x"
( while :; do curl -s -o /dev/null --max-time 2 -X DELETE "$base/api/streams?src=probe"; done ) &
( while :; do
    curl -s -o /dev/null --max-time 2 -X PUT "$base/api/streams?name=probe&src=rtsp://127.0.0.1:9/x"
    curl -s -o /dev/null --max-time 2 -X DELETE "$base/api/streams?src=probe"
  done ) &
( while :; do curl -s -o /dev/null --max-time 2 "$base/api"; done ) &
( while :; do curl -s -o /dev/null --max-time 2 "$base/api"; done ) &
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
