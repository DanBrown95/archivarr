# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

Archivarr is a self-hosted, offline-first tracker that backs up a media library onto a rotating set of external drives. It ships as a single static Go binary with the Vue 3 frontend embedded, and runs in one unprivileged Linux Docker container. `ARCHITECTURE.md` has the full design, including the data model, scan and backup flows, and auth. `CONTRIBUTING.md` covers workflow and the release process.

## Commands

The app targets **Linux only**. `internal/drive/usage.go` uses `syscall.Statfs`, so `internal/drive`, `internal/api` and `cmd/archivarr` do not compile on Windows/macOS. The other `internal/*` packages build and test natively.

```bash
# CI gate (all three must pass): gofmt, vet, test
gofmt -l .                       # must print nothing
GOOS=linux go vet ./...          # GOOS=linux lets vet type-check drive/api on a Windows host
go test ./...                    # Linux/WSL only; on Windows, test the portable packages:
go test ./internal/db/ ./internal/jobs/ ./internal/backup/ ./internal/scan/ ./internal/importer/ ./internal/pathfilter/ ./internal/hash/ ./internal/util/

# Single test
go test ./internal/jobs/ -run TestName -v

# Full suite on Linux from any host
docker build --target test .

# Run locally (Docker Desktop): ./local/mnt is the simulated drive root and ./local/config holds the DB
docker compose -f compose.local.yml up --build
./build.sh -f compose.local.yml up --build   # same, but stamps VERSION from `git describe`

# Frontend hot-reload (Vite on :5173 proxies /api to the backend on :7979)
npm --prefix web install
npm --prefix web run dev
npm --prefix web run build       # writes web/dist, which go:embed picks up
```

There is no frontend linter or test suite. CI (`.github/workflows/ci.yml`) runs only gofmt, `go vet` and `go test`, then builds the Docker image.

**Runtime config** is env-only (`internal/config/config.go`): `ARCHIVARR_PORT` (7979), `ARCHIVARR_CONFIG_DIR` (`/config`, holds `archivarr.db`), `ARCHIVARR_SCAN_ROOTS` (comma-separated, default `/mnt`; where mounted drives are discovered), `ARCHIVARR_MONITOR_INTERVAL` (seconds, 30), `ARCHIVARR_WORKERS` (4), `ARCHIVARR_AUTOMATION_PAUSED`, `ARCHIVARR_LOG_LEVEL`, `ARCHIVARR_LOG_FORMAT` (`text`|`json`). The image runs as fixed uid/gid 1000; the `PUID`/`PGID` in `docker-compose.yml` are not honored yet.

## Architecture

**Wiring:** `cmd/archivarr/main.go` does the setup in this order: config from env → `db.Open` + `Migrate` → drive `Monitor` goroutine → `scan.Engine` + `backup.Runner` → `jobs.Manager` (worker pool + scheduler) → `api.NewRouter`. Dependencies are passed in as struct fields, with no globals. For example, `backup.Runner.DiskFree` is injected so the backup package does not import `drive`, and that is why it stays testable off Linux.

**Database is the source of truth.** SQLite via pure-Go `modernc.org/sqlite`, with no CGO:
- It deliberately uses a rollback journal and **not WAL**, plus `SetMaxOpenConns(1)`. WAL breaks on bind-mounted filesystems. Don't "optimize" this.
- Migrations are `migrations/NNNN_*.sql`, embedded and applied in lexical order at startup and tracked in `schema_migrations`. Add a new numbered file; never edit an applied one.
- Timestamps are stored as unix-seconds INTEGERs, and the API converts them to RFC3339.
- "Pending" is derived, not stored: a present `media_items` row with no `backups` row on **any** destination. Each file needs one copy somewhere across the rotating set (archive model, not a per-drive mirror). Re-queuing a dead destination (`POST /api/recovery/destination/{id}`) means deleting its `backups` rows.
- The schema's CHECK constraints still allow drive role `both` and job types `verify`/`prune`. These are legacy values and the code never writes them, so don't treat them as supported features.
- `settings` is a key/value table. User settings (exclude globs, include extensions, scan interval, hash-on-scan) are a single JSON blob under `app.config` (`db.AppSettings`). The pause state and the API key are also stored there.

**Drive identity:** destinations are identified by a marker file `.archivarr/drive-id` at the drive root, not by mount path. Sources are identified by their configured root path. A drive is either a source or a destination, never both, and the API rejects a source and destination whose paths overlap. Each backup also writes a DB snapshot to `<dest>/.archivarr/archivarr.db`. The `import` job prefers that snapshot (`internal/importer/snapshot.go`) and falls back to walking the filesystem (`importer/destination.go`) to adopt existing copies.

**Jobs (`internal/jobs`):** the three job types are `scan`, `backup` and `import`, each with a typed `*Params` struct serialized into `jobs.params_json`. The job queue is persisted in the DB. On startup, jobs that were `running` are marked `failed` (they are not resumed), and `queued` jobs are re-enqueued. A keyed mutex allows only one writer per destination drive at a time, covering both backup and import. Each job has an origin, `auto` or `manual`. The scheduler (`jobs/scheduler.go`, a one-minute tick) creates two kinds of `auto` job. It creates **scan** jobs for every source on the `scanIntervalMinutes` setting. It also creates **scheduled backups** at `backupTime` on `backupDays`, in the container's `TZ`. A scheduled backup sends every online source's pending files to the single connected destination with the most free space. Using one destination per run keeps two drives from copying the same file. If no destination is connected, if a backup is already queued or running, or if automation is paused, the run is skipped and only recorded in the `scheduler.backup_state` setting (shown on the Activity page). A slot missed by more than 10 minutes (the server was down) is skipped, not caught up. The last scan and backup runs are stored in `settings`, so a restart neither repeats nor skips a run. Imports are always manual. Pausing automation (indefinitely, or until `automation.paused_until`) holds `auto` jobs in `queued` and stops the scheduler from creating new ones, but `manual` jobs still run. The drive monitor keeps running while paused.

**Path filters:** `internal/pathfilter` holds the include/exclude rules shared by scan, backup and import. Backup re-applies the *current* rules, so settings changed since the last scan are honored.

**Backup safety invariants** (`internal/backup`):

- The copy is hashed while it is written (XXH3-128) into `<dest>.archivarr-tmp`, then fsync'd, size-checked and mtime-preserved, and finally atomically renamed into place.
- If the source already had a known hash and the copy doesn't match it, Archivarr deletes its own copy and the file stays pending.
- If a file already exists at the destination path, it is hashed. A match is *adopted* (recorded, not copied). A mismatch is a *conflict*: the file is left untouched and reported.
- The backup stops cleanly when `DiskFree` reports the next file won't fit.
- Archivarr never overwrites or deletes anything on a drive that it didn't put there.

**API (`internal/api/router.go`):** chi under `/api`, with the SPA fallback for everything else. There are three auth tiers:
- Public: `health`, `auth/status|setup|login`.
- **Session only:** logout, account changes, and API-key view/regenerate. A leaked key must not be able to rotate itself.
- **Session or API key:** the `X-Api-Key` header or `Authorization: Bearer`, used for the data routes. The `?apikey=` query form is deliberately unsupported.

Use `s.serverError` for unexpected errors so SQL and path details never reach clients. Request bodies are capped at 1 MiB.

**Frontend (`web/src`):** Vue 3 + Naive UI + Pinia. All HTTP goes through `api.js`, a thin fetch wrapper. A 401 triggers a global redirect to login, except for auth-bootstrap calls, which pass `skipAuthRedirect`. The `router.js` `beforeEach` guard forces `/setup` until an admin exists. `web/dist` is committed (minus `assets/`, which is gitignored) so `go build` works without Node, and the Dockerfile replaces it with a fresh build. A local `npm run build` rewrites `web/dist/index.html` with new asset hashes. Don't commit that churn unless it's intended.

## Conventions

- PRs target **`develop`** (never `master`). Rebase on `develop` rather than merging it in. Keep each PR to one feature or fix.
- Use Conventional Commits for commits/PR's with `feat(<scope>): …` or `fix(<scope>): …` etc.
- Go code is formatted with `gofmt` (tabs). Use LF line endings (enforced by `.gitattributes`, since CRLF trips the gofmt gate).
- Backend tests use real SQLite in `t.TempDir()` (see `openTestDB` in `internal/db/db_test.go`) and real temp directories as drives.
