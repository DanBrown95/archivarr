# Architecture

This document describes how Archivarr is built, for contributors. For usage, see
[`README.md`](README.md); for planned work, see [`TODO.md`](TODO.md).

## Philosophy

Archivarr is **offline-first**: the SQLite database is the source of truth for
what exists and where every backup copy lives. Physical drives are things you
*reconcile against* when they're connected — you can plan backups and assess loss
with nothing plugged in.

It ships as a **single static Go binary** with the Vue frontend embedded
(`go:embed`), running as **one unprivileged Docker container**.

## Platform & stack

Archivarr targets **Linux** and runs as a Docker container (tested intent: UGREEN,
Synology, TrueNAS, generic Linux + Docker). There is no native Windows build —
`DiskUsage` relies on `syscall.Statfs`, so develop and test via Docker or a
Linux/WSL environment (see [`CONTRIBUTING.md`](CONTRIBUTING.md)).

- **Backend:** Go (`net/http` + `chi`), SQLite (pure-Go `modernc.org/sqlite`)
- **Frontend:** Vue 3 + Naive UI, embedded into the Go binary via `go:embed`
- **Packaging:** one static binary, one container

## Core concepts

| Concept | Meaning |
| --- | --- |
| **Source** | A library you want protected (e.g. your media folder), identified by its configured root path. Always-on. |
| **Destination** | A rotating external drive that receives backup copies, identified by a marker file so it's recognized at any mount path. |
| **Drive** | A `source` or a `destination` (never both — a drive can't safely back up to itself). Exists in the DB whether or not it's currently mounted. |
| **Media item** | A file on a source: path (relative to the source root), size, mtime, and an optional content hash. |
| **Backup** | A record that a media item was copied to a destination drive, with a verification hash and timestamp. |
| **Job** | A unit of background work (scan / backup) with progress, a log, and a status. |

### Drive identity (and why the container is unprivileged)

Mount paths are unstable (`/mnt/usb1` today, `/mnt/usb3` tomorrow), so Archivarr
does **not** identify drives by path:

- **Destinations** get a small marker file (`.archivarr/drive-id`) written to
  their root. The drive is recognized by that id wherever it mounts.
- **Sources** are identified by their configured root path (always-on).

Because identity is purely filesystem-level, the container needs **no `/dev`
access and no privileged mode** — just a bind mount of where drives appear (e.g.
`/mnt`). Filesystem UUID is captured opportunistically as metadata when readable,
but never required.

## Data model (SQLite)

```
drives        id, label, role(source|destination),
              marker_id (destination identity), root_path (source identity),
              fs_uuid (metadata), last_mount_path, capacity_bytes, free_bytes,
              online, last_seen_at, notes, created_at

media_items   id, source_drive_id, rel_path, size, mtime,
              content_hash, hash_algo, present, last_scanned_at
              UNIQUE(source_drive_id, rel_path)

backups       id, media_item_id, dest_drive_id, dest_rel_path, size,
              copied_at, verified_at, verify_hash, status
              UNIQUE(media_item_id, dest_drive_id)

jobs          id, type, status, params_json, progress, stats_json, log,
              created_at, started_at, finished_at

settings      key, value          -- e.g. pause state, scan config (JSON blob)
```

Key derived queries:

- **Pending (not yet backed up):** present `media_items` with no `backups` row.
- **A source drive died — what's recoverable & where:** join `media_items` for
  that source to their `backups` (and the destination labels). Items with no
  backup are unrecoverable.
- **A destination died — re-queue:** delete its `backups` rows; the affected items
  reappear as pending automatically.

## Package layout

```
cmd/archivarr/     entry point: wires config, db, monitor, jobs; embeds frontend
internal/
  config/          env-based runtime config
  db/              open/migrate, query layer (drives, media, backups, jobs, settings, stats)
  drive/           marker-file identity, disk usage, mount discovery, online monitor
  scan/            filesystem walk, size/mtime change detection
  pathfilter/      shared include/exclude glob rules (used by scan + backup + import)
  hash/            XXH3 (128-bit) content hashing, streaming + incremental
  jobs/            worker pool, scheduler, per-destination serialization, dispatch
  backup/          copy + verify engine (hash-while-copy, atomic rename, DB snapshot)
  api/             chi router, REST handlers, auth (bcrypt + session cookie), embedded SPA serving
web/               Vue 3 + Naive UI; built to web/dist and embedded
migrations/        embedded *.sql schema migrations (applied at startup)
```

## How a scan works

1. Resolve the source's root path and walk it.
2. For each file, compute a **quick signature** (size + mtime) and compare to the
   in-memory snapshot of existing rows: new / changed / unchanged / reappeared.
3. Files matching the include/exclude rules are skipped.
4. Rows present last time but not seen now are marked **not present** (they drop
   out of "pending" and the active media view).

Change detection uses size + mtime only — fast even for large libraries. Content
hashing is **lazy by default** (it happens during backup), or eager when
requested.

## How a backup works

1. Resolve the source root and the destination's current mount path (both must be
   online).
2. Select files to copy — everything pending for the source, or a specific list —
   then drop any that the **current** `pathfilter` include/exclude rules match, so
   a backup honors settings changed since the last scan.
3. For each file: check free space; **stream-copy while hashing in one pass**
   (`io.MultiWriter` into a temp file); `fsync`; verify size; preserve mtime;
   **atomically rename** into place. If a prior hash exists and the copied bytes
   don't match, the copy is rejected and the file left pending.
4. Record the `backups` row (with the verification hash).
5. When the destination fills, stop cleanly with remaining-count info (resume on
   the next drive).
6. Write a snapshot of the tracking DB to `<dest>/.archivarr/archivarr.db` so a
   backup is self-describing even if the database/source is lost.

## Jobs, scheduling, and pause

- A bounded **worker pool** consumes a persistent job queue. Jobs survive process
  restarts (interrupted `running` jobs are recovered; `queued` ones re-enqueued).
- **One writer per physical destination drive** at a time (a keyed mutex), since a
  single spinning disk hates concurrent writes.
- A **scheduler** can enqueue scans for every source on an interval.
- It can also run **scheduled backups** at a time of day on chosen weekdays
  (container `TZ`). When a run comes due, every online source's pending files are
  backed up to the *one* connected destination with the most free space. Picking a
  single destination keeps two drives from receiving copies of the same file, which
  fits the archive model. If no destination is connected, the run is skipped. A
  full drive stops as it does for a manual backup, and the next scheduled or manual
  backup continues. Runs missed while the server was down aren't caught up later.
  Each run's outcome is recorded, skips included, and shown on the Activity page.
  When the last scan and backup ran is stored in the DB, so restarts don't re-run
  or lose them.
- Each job records an **origin** — `auto` (scheduler) or `manual` (user, via the
  UI/API). The **pause** (timed or indefinite) suspends *automation*: `auto` jobs
  are held `queued` until resume, while `manual` jobs run regardless — you stay in
  control by hand. The scheduler also skips creating `auto` jobs while paused, so
  nothing piles up. The drive monitor keeps running during pause (it's read-only
  status, and manual backups need current drive state).
- Queued (not-yet-started) jobs can be cancelled individually or cleared in bulk;
  cancelling marks them `cancelled` so the worker skips them when dequeued.

## Authentication

The app is **locked down by default**: until an admin account exists, the API
reports `setupRequired` and the SPA forces first-run account creation. After
that, every `/api/*` route except `health` and the auth bootstrap
(`auth/status`, `auth/setup`, `auth/login`) requires a valid session.

The design mirrors the proven Servarr (Radarr/Sonarr) forms-auth model, with its
known rough edges sanded off:

- **Passwords**: bcrypt (cost 12) via `golang.org/x/crypto/bcrypt` — salting and
  constant-time comparison are built in.
- **Sessions**: server-side rows keyed by a 256-bit `crypto/rand` token, in an
  `HttpOnly`, `SameSite=Lax` cookie (`Secure` when the request is TLS or a proxy
  set `X-Forwarded-Proto: https`). 30-day **sliding** expiry. Being server-side,
  sessions are *revocable* — logout deletes the row, and a credential change
  wipes all of a user's sessions then issues a fresh one (so other devices are
  signed out). This is the main improvement over Servarr's stateless ticket.
- **CSRF**: `SameSite=Lax` plus the JSON-only fetch API (cross-site forms can't
  send `application/json`), matching Servarr's posture without token machinery.
- **Brute force**: a small in-memory per-IP failed-login throttle. Not a
  substitute for an edge rate limiter — just a speed bump.
- **API key** (automation): the data API (`stats`, `media`, `drives`, `jobs`,
  etc.) also accepts a key via the `X-Api-Key` header or `Authorization: Bearer`
  — for dashboard widgets (Homepage/Homarr) and job-triggering scripts. The
  `?apikey=` query form is *not* supported, to keep keys out of request logs.
  The key is generated lazily, stored readable in `settings`, and managed
  (view/regenerate) through **session-only** routes, so a leaked key can't rotate
  itself or change the account. Liveness monitoring uses the public
  `/api/health` endpoint and needs no key.

Single-user today; the `users` table allows more rows so multi-user/roles stay a
future option without a migration.

## Notable technical choices

- **Pure-Go SQLite** (`modernc.org/sqlite`) → CGO-free static binary.
- **Rollback journal + single connection** (not WAL): WAL needs shared-memory
  mmap that bind-mounted filesystems don't support, and locks the file
  exclusively (blocking external DB viewers). A single connection serializes
  access and removes lock contention — plenty for a low-traffic, single-user app.
- **XXH3-128** for content hashing — ~10× faster than SHA-256 across large
  libraries, with ample collision resistance for file identity/integrity.
- **Timestamps stored as unix seconds (INTEGER)** for driver-agnostic scanning;
  the API converts to RFC3339.
- **Embedded frontend** (`go:embed`) — one artifact to ship and run.
