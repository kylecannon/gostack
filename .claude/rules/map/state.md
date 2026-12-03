---
paths:
  - "internal/persist/**"
  - "internal/store/**"
  - "internal/blob/**"
verified-at: 938d9d26171db17ffcac6c476af1e3f1cc22a0e4
---
# State and persistence
Per-account and per-region state containers, the engine that saves service state to disk and loads it back, and the store for blob bodies.
- Entry points: `internal/persist/engine.go` (Engine, Snapshotter, Flush, Load, MarkDirty), `config.go` (Format, Config), `assets.go`, `blob-store.go`, `follow.go` (Follower, Leader); `internal/store/bundle.go` (`Bundle[S]`); `internal/blob/ephemeral.go`.
- How it works:
  - `store.NewBundle` creates one state per account and region on first use. Reset empties states in place.
  - A service persists through `Snapshot(io.Writer)` and `Restore(io.Reader)`. A failed Restore leaves the service empty.
  - Files go to `<PERSIST_BASE_DIR>/<svc>/store.json` or `store.bin`.
  - Writing: temp file, fsync, then an atomic rename, through an `os.Root`. Formats no longer configured are removed only after the configured ones are safe.
  - Loading:
    - The configured formats are tried in order, then any other known format.
    - An unloadable file is moved aside; a newer version's (`Versioned`) is left and the service is off.
  - MarkDirty arms the flush timer. A flush runs in two passes:
    1. Snapshot services in `saveOrder` (no asset sync first, then shortest last Snapshot, name breaks ties), and rename those with no pending asset sync.
    2. Sync the assets, then rename the deferred services.

    Followers save right after their leader.
  - Blobs live under `<base>/<svc>/assets/.gostack/`. The sync method is chosen per OS (`assets-sync_{linux,darwin,other}.go`). The ephemeral store keeps bodies in memory and spills to an unlinked temp file.
  - Each service versions its own snapshot (`{"v":1,...}`); the engine reads that version (`Versioned`) only to refuse a newer one.
- Touches:
  - `cmd/gostack/start.go`, which builds the engine and loads state;
  - `internalapi` state routes;
  - every service's `snapshot.go`;
  - S3's blob store, built with `persist.NewBlobStore` in `cmd/gostack/services.go`.
- Watch out:
  - A failed asset fsync or syncfs is final. The service becomes `ErrUnsafe` (no save, no load) until restart, and health reports `persisted: false`.
  - S3 must open its assets before Load, and call `UseBlobs` only after it (`cmd/gostack/services.go`).
  - With persistence off, `persist.New` still returns an Engine whose methods do nothing.
