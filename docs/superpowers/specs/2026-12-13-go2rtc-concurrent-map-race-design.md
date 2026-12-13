# Patched go2rtc image (concurrent map writes race) — design

Date: 2026-12-13. Repo: fork `zavaruev/nvr`. Status: implemented and closed out 2026-12-13 — live image `ghcr.io/zavaruev/go2rtc:1.10.0-patched.3@sha256:55d8abc2ec888f1a5763148dc1a5c61fcd3e581b33fb5cef81f58c171483e63f` built by GitHub Actions (run on commit 50aa7e92, all gates incl. race reproducer green), final cutover 13.12.2026 14:22 MSK via clone-recreate with host-project labels normalized, all six rooms feeding audio (pantry included). Provenance path: 13:32 MSK local `.1` (caught by final review I-1) → 13:59 MSK CI `.2` → 14:22 MSK CI `.3` (adds `api.SetInfo` for the rtsp startup writer, version/revision ldflags stamps, OCI labels). The voice-gateway watchdog (`scripts/camera_watchdog.sh`) gained an empty-`go2rtc.yaml` guard restoring the `.good` backup + restarting only `nvr-go2rtc-1` — the seatbelt for any future crash that lands in PatchConfig's truncate-then-write.

## Why

13.12.2026 11:05 MSK the live `nvr-go2rtc-1` (stock `alexxit/go2rtc:1.9.14`,
revision b5948cf) died with `fatal error: concurrent map writes` in
`internal/streams/api.go:101` — the `DELETE /api/streams` branch deletes from
the package-level streams map with the builtin `delete`, bypassing
`streamsMu`, while another API request writes or iterates the same map.
Go runtime aborts the whole process; this is upstream
[AlexxIT/go2rtc#2443](https://github.com/AlexxIT/go2rtc/issues/2443)
(open, assigned 2026-08-23; fix PR #2444 closed unmerged 2026-09-02).
Verified present in the latest release v1.10.0 (2026-11-29): raw
`delete(streams, src)`, unlocked `ResponseJSON(w, streams)`, unlocked
`streams[src]` reads and DOT iteration are all still there. So upgrading
1.9.14 → 1.10.0 does not fix it.

The crash compounded: go2rtc rewrites its own `go2rtc.yaml` when streams are
registered/removed via the API (`app.PatchConfig`). The fatal error hit
during that save, leaving the file at 0 bytes (mtime 11:05:07 MSK, matching
the crash). Docker `unless-stopped` restarted the container on default ports
1984/8554 instead of the deployment's 11984/18554; the NVR backend and the
voice gateway both dial 11984 and could not heal it. All six voice rooms lost
audio until the config was restored from the `go2rtc.yaml.good-20261207`
backup by hand. The same empty-file incident already happened once on
07.12.2026 (recorded in that backup's header).

Contributing observation, out of scope: the dying instance had ~134k
goroutines after ~48 h uptime (producer reconnect churn). Not addressed here.

Concurrent `/api/streams` callers in this stack are normal operation: NVR
backend (`RegisterStreams` PUT, `EnsureRoomAlias`, status-monitor prune),
voice-gateway heal (DELETE+PUT), web UI / rtsp-proxy polling. The exact pair
that overlapped at 11:05:07 is not provable from logs (go2rtc does not log
API callers); the race site is proven by the crash stack.

## Goal

Ship our own go2rtc image with both races from PR #2444 fixed — plus, after
final review, the slice snapshots in Stream/Producer `MarshalJSON`,
`AppendDOT`, `Sources` and `Producer.SetSource` that the same review found
still racing producer/consumer churn (verified with a `-race` unit test:
10 DATA RACE reports before, 0 after). Built by GitHub Actions in this fork
and published to GHCR, pinned **by digest** in the live NVR compose. This
removes the known fatal trigger; it does not make `PatchConfig` atomic, so
an unrelated crash mid-save could still empty the yaml — see Risks. When
upstream merges the fix, moving to stock becomes a one-line compose change.

## Non-goals

- Changing backend/gateway client behaviour (no serialization work; the
  binary fix makes overlapping calls safe).
- Fixing the goroutine leak or the pantry stream's stale address in the
  restored yaml — separate issues, separate changes.
- Auto-updating go2rtc base versions; base bumps stay deliberate manual work.

## Approach chosen

**GitHub Actions → GHCR, patched build of a pinned upstream tag.**

Alternatives considered:
- *Local build only* (Dockerfile + patch in repo, `docker compose build` on
  the host): works and matches the deployment's offline philosophy, but the
  image then exists only on this host with no versioned artifact. Rejected
  in favour of GHCR now that auto-build is wanted; a local build from the
  same Dockerfile remains the fallback path and costs nothing extra.
- *Upgrade to v1.10.0 stock*: does not fix the race (verified above).
  Rejected.
- *Client-side serialization / avoiding DELETE*: cannot close the
  GET-iteration vs PUT-write half of the race and needs cross-process
  locking between backend and gateway. Rejected as the sole fix.

### Pieces

1. **`docker/go2rtc/` in this repo**
   - `racefix.patch` — PR #2444 ported to v1.10.0:
     - `internal/streams/api.go`: DELETE branch calls the existing locked
       `Delete(src)`; list endpoint encodes a locked snapshot
       (`GetAll()`); single-stream GET reuses the `Get(src)` result instead
       of re-reading `streams[src]`; DOT path iterates the snapshot.
     - `internal/streams/streams.go`: add `GetAll()` locked snapshot helper.
     - `internal/api/api.go`: `apiHandler` copies `app.Info` under the lock
       and encodes the copy (the second race from #2443; our healthcheck
       polls `GET /api` every 30 s, so both races are in scope).
   - `Dockerfile` — multi-stage: `golang` builder (version from upstream
     `go.mod` at the pinned tag) compiles the patched tree; final image is
     alpine + `ffmpeg` + `tini`, mirroring the official image layout. ffmpeg
     is load-bearing: our deployed config uses `ffmpeg:` alias sources
     (`*_audio` streams), an image without ffmpeg silently breaks them.
     Entrypoint mirrors upstream: `tini -- go2rtc -config /config/go2rtc.yaml`.
   - `build-local.sh` — mirrors CI locally (clone pinned tag → apply patch →
     docker build) so the host can rebuild offline if GHCR is unreachable.

2. **CI: `.github/workflows/go2rtc-image.yml`**
   - Triggers: push touching `docker/go2rtc/**` or the workflow itself, plus
     `workflow_dispatch`. Permissions: `packages: write`.
   - Steps: checkout this repo; checkout `AlexxIT/go2rtc` at pinned tag
     `v1.10.0`; `git apply docker/go2rtc/racefix.patch` (fails loudly if the
     base drifts); buildx build `linux/amd64` (host platform); push to
     `ghcr.io/zavaruev/go2rtc` with tags `1.10.0-patched.1` and
     `1.10.0-patched` (no floating `latest`).
   - Package visibility: the image contains only a binary (no credentials;
     config is host-mounted), so the GHCR package is made public — the host
     then pulls without registry credentials. Verify pull from the host
     before cutover.

3. **Live compose cutover** (`/mnt/media/docker-compose/nvr/docker-compose.yml`)
   - `go2rtc.image: ghcr.io/zavaruev/go2rtc:1.10.0-patched.1` (exact pin,
     replacing `alexxit/go2rtc:1.9.14` and its "tested on the bench" comment
     updated to say why).
   - First establish which compose project actually manages the running
     `nvr-go2rtc-1` (its labels point at a `/work/nvr` working dir, unlike
     the backend's `/mnt/media/docker-compose/nvr`) and edit that file;
     recreate only the go2rtc service. If the managing project cannot be
     identified cleanly, recreate the container via the Docker API with
     cloned config and the new image (the pattern already used for gateway
     and router in the voice stack).

## Verification gates (all before/regardless of cutover)

1. **Race reproducers from #2443 against the patched binary** in a throwaway
   container (minimal config, own ports): two concurrent
   `DELETE /api/streams` loops interleaved with PUT creates, and two
   concurrent `GET /api` loops — stock dies in <1 s; patched must survive
   60 s of hammering. Plus upstream unit tests for the touched packages
   (`go test ./internal/streams/... ./internal/api/...`) in the builder.
2. **Smoke**: patched image with a copy of the live go2rtc.yaml on a bridge
   network (no host ports): starts, `/api` answers, `/api/streams` lists the
   configured streams, `ffmpeg -version` works in-image.
3. **Cutover checks**: container healthy, logs show
   `listen addr=127.0.0.1:11984` / `:18554`, gateway `feed rms` resumes in
   all rooms, no `fatal error` in go2rtc logs.

## Rollback

One line: set the image back to `alexxit/go2rtc:1.9.14` and recreate the
go2rtc service. The config file format is unchanged by the patch (same
PatchConfig paths), so rollback needs no config surgery. The restored
`go2rtc.yaml.good-20261207` backup stays where it is.

## Risks

- Patch port mistakes → mitigated by gate 1 (the reproducers fail on stock
  in under a second; a bad port either fails to apply or fails the repro).
- GHCR pull from host blocked/auth → mitigated by public package + pre-check;
  fallback is `build-local.sh` producing the identical image locally.
- Base drift: bumping the pinned tag later requires re-porting the patch;
  CI's `git apply` failure makes that loud, not silent.
- The streams-map race fix does not by itself make config saves atomic
  (PatchConfig still truncates-then-writes). A future crash from another
  cause during a save could still empty the file. Defence in depth for
  later, out of scope here: watchdog restoration of the yaml if it is
  empty while go2rtc is up on default ports.
