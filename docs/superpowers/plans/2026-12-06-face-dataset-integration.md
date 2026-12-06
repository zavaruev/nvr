# Face Dataset Integration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the forked NVR the single owner of face recognition samples and person cards, with HTTP endpoints compatible with the three services that currently call face-recognition:8090.

**Architecture:** New `face_samples` table + multi-sample matching in `RecognitionService` (with cache invalidation), new NATS `ai.face.analyze` in `ai-detector`, new integration-token HTTP group in the Go backend. Other services switch by changing `FACE_API_URL` only; duplicate containers are retired after validation gates.

**Tech Stack:** Go 1.22 / chi / pgx, Python 3.x / insightface / NATS, SQL migration 064, React for the card UI (later task).

**Spec:** `docs/superpowers/specs/2026-12-06-face-dataset-integration-design.md`

## Global Constraints

- NVR AGENTS.md: comments in Russian and explain WHY; no commit without an explicit user command; Go 1.22 stays; migrations are paired `.up.sql`/`.down.sql`; no installation-specific constants in code — use env. The next free migration number is 069 (064..068 already exist upstream).
- Quality defaults copied verbatim: `DET_SCORE_THRESHOLD=0.6`, `MIN_FACE_SIZE=60`, `RECOGNITION_THRESHOLD=0.35`, `MAX_SAMPLES_PER_PERSON=24`, `ENROLL_DEDUP_COSINE=0.98`, `MIN_BLUR_SCORE=20`, `MIN_BRIGHTNESS=30`, `MAX_BRIGHTNESS=235`, `ENROLL_CROSS_MATCH_LIMIT=0.6`.
- `FACE_API_TOKEN` empty means fail closed (503), never an open endpoint.
- An empty `faces[]` means "no face"; it must never mean "model unavailable" (503 in that case).
- No camera state changes (reboot, wifi bounce, config writes) without an explicit user instruction.

## Review Focus

- A failed/empty analyzer result reaching `/recognize` as an empty face list → test with an analyzer stub returning `available=false` expects 503.
- Stale 30 s cache after a sample write → test that `InvalidateFaces` makes a new sample affect `MatchFace` immediately.
- Cross-person enrollment accepting a sample of a different person → test with the measured 0.6 limit.
- Mixed embedding dimensions from a different model silently compared → test that mismatched lengths are skipped.
- `200` with no faces interpreted as success by callers → contract test asserts `faces: []` plus explicit `model_ready: true`.

---

### Task 1: Migration and domain types

**Files:** Create `backend/migrations/069_face_samples.up.sql`, `backend/migrations/069_face_samples.down.sql`, `backend/internal/domain/face_samples.go`.
**Interfaces:** Produces `domain.FaceSample` and `domain.FaceAnalysis` used by later tasks.

- [ ] Write migration: `face_samples(id uuid pk, face_id uuid fk known_faces on delete cascade, embedding real[] not null, photo_path text not null, thumb_path text not null default '', det_score double precision, face_size int, blur_score double precision, brightness double precision, source text, created_at timestamptz default now())`, index on face_id. Down: drop table.
- [ ] Verify SQL with `psql` against a scratch DB or by applying to a copy; check that `down` fully reverses `up`.
- [ ] Add domain structs: `FaceSample{ID uuid.UUID, FaceID uuid.UUID, Embedding []float32, PhotoPath, ThumbPath string, DetScore float64, FaceSize int, BlurScore, Brightness float64, Source string, CreatedAt time.Time}`, `FaceProbeAnalysis{Embedding []float32, Bbox [4]int, DetScore float64, FaceSize int, BlurScore, Brightness float64}`.
- [ ] Run `gofmt -l` on the new Go file; expect no output.

### Task 2: Sample repository + multi-sample matching

**Files:** Modify `backend/internal/repository/postgres/recognition_repo.go`, create `backend/internal/repository/postgres/face_samples.go`, modify `backend/internal/service/recognition_service.go`.
**Interfaces:** Consumes `domain.FaceSample`; produces `RecognitionService.InvalidateFaces()`, repo `FaceSampleEmbeddings(ctx) (map[string][][]float32, error)`.

- [ ] Write a Go test with a fake `RecognitionRepository` asserting `MatchFace` picks the best of several samples, skips a different-dimension vector, and sees a new sample immediately after `InvalidateFaces()`.
- [ ] Run it in the golang:1.22-alpine container; expect FAIL (interface/method missing).
- [ ] Implement repo methods `AddFaceSample`, `ListFaceSamples`, `DeleteFaceSample`, `FaceSampleEmbeddings`, using the existing `embeddingToFloats` helper and `REAL[]` scanning.
- [ ] Extend `RecognitionRepository` with `FaceSampleEmbeddings`; in `refreshFaces`, keep one `faceEntry` per sample (same id/name/blocked), falling back to the legacy `known_faces.embedding` when a face has no samples; add `InvalidateFaces()` setting `facesAt` to zero under the mutex.
- [ ] Run the test; expect PASS. Run `go test ./internal/service/... ./internal/repository/postgres/...`.

### Task 3: ai-detector analyze subject

**Files:** Modify `ai-detector/recognition.py`, `ai-detector/main.py`; create `ai-detector/test_face_analyze.py`.
**Interfaces:** Produces NATS subject `ai.face.analyze` reply `{faces:[...], available:bool, error:string}`.

- [ ] Write a Python test for a `face_probe_quality()` helper: blur/brightness from a synthetic crop, and that a 1-face probe produces bbox/det_score/size.
- [ ] Run it inside the running `nvr-ai-detector-1` container; expect FAIL.
- [ ] Implement `face_probe_quality(img, bbox)` (Laplacian variance + mean brightness, copied from face-captures) and the NATS handler reusing `face_holder` with an explicit "face recognition is not ready" reply (not an empty list).
- [ ] Run the test; expect PASS. Verify the subject is subscribed with a live NATS request `ai.face.analyze` using an existing snapshot (no camera state change).

### Task 4: Integration HTTP endpoints

**Files:** Create `backend/internal/nats/face_analyzer.go`, `backend/internal/api/handlers/integration_auth.go`, `backend/internal/api/handlers/face_integration.go`; modify `backend/internal/api/router.go`.
**Interfaces:** Consumes `FaceAnalyzer.Analyze`, `RecognitionService`, sample repo, `StorageService`; produces endpoints under `/api/v1/integration/faces`.

- [ ] Write Go httptest tests: empty token → 503; analyzer unavailable → 503 not `200 []`; `/recognize` contract fields; `/samples` quality gate rejects blur<20 and accepts a good frame; deleting a sample invalidates the cache.
- [ ] Run; expect FAIL.
- [ ] Implement Go NATS client for `ai.face.analyze` with the same reply struct as Task 3; constant-time Bearer/X-Integration-Token check; handlers with multipart input and quality gates from env.
- [ ] Wire routes outside the JWT group with the token middleware; `WithFaceAnalyzer` on the handler in `router.go`.
- [ ] Run tests; expect PASS. Run `go build ./...`.

### Task 5: Validation on real frames, then cutover

**Files:** none in the fork; only env changes in other repos.

- [ ] Replay existing `face-captures/captures/**` frames through `/api/v1/integration/faces/recognize`; compare names/confidences to the :8090 baseline.
- [ ] Import `known_faces/*.npy` samples through `/samples`; confirm no false cross-person accepts.
- [ ] Switch `FACE_API_URL` in `face-captures/docker-compose.yml`, `voice_gateway/docker-compose.yml`, `identity/docker-compose.yml`; verify one real arrival with no false wake or missed greeting.
- [ ] Only then stop `face-recognition` and `face-retrain` under a `legacy` profile and archive the old `.npy` gallery. Ask the user before any commit/push of these repos.
