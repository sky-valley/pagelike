# 0007: A backup only reads, and the runtime clears its own stale uploads

- **Status:** accepted
- **Date:** 2026-12-21
- **Evidence:** `cmd/pagelike/backup_test.go`, `cmd/pagelike/backup_root_test.go`,
  `internal/store/sweep_test.go`, `test/durability/backup_test.go`

## Context

`pagelike backup` was documented as an online snapshot, and was not one. It
opened each site the way the runtime does, and opening a site writes its
schema and removes every file under `blobs/` that no committed document
names. An upload is stored as a file before the transaction that names it
commits, so a backup running beside a serving runtime could delete an upload
that was still being saved: the write then failed, or was acknowledged with
its bytes gone. The only safe way to use it was to stop the runtime first,
and a stopped runtime refuses every request and ends every stream.

That removal on open was also the only thing that cleared uploads no document
ever came to name (a write refused after its bytes were stored, a request cut
off, a replaced file). A runtime restarted for every backup was swept every
time; one that is not restarted would keep them for as long as it ran.

## Decision

1. **A backup opens nothing for writing.** Each site's database is copied
   with `VACUUM INTO` over a read-only connection, which is one read
   transaction: the copy is the site as it was at one moment. Then exactly the
   blobs that copy names are copied. The control database is copied the same
   way. Nothing in the data directory is written, swept or migrated, so the
   command is safe beside the runtime and is what the documentation said.
2. **A blob the copy names and the disk no longer has is reported, not
   fatal.** The site is backed up without it and the command says which blob,
   on standard error. A site deleted while the backup runs is left out.
   A site whose database cannot be read fails the backup.
3. **The runtime removes its own stale uploads.** Once a minute, with the
   event pruning, each open site removes blob files that no document has
   named for an hour (`SweepStaleBlobs`). "For an hour" is counted by the
   process's own monotonic clock from the first sweep that found the file
   unnamed, never from the file's date, so a clock set forward cannot age an
   upload that is being saved. Saving the same bytes again starts the hour
   over, under the lock the sweep removes under. Temporary files of an upload
   in progress are never touched. The sweep on open stays as it was: nothing
   else has the site open then.

## What it rests on

- SQLite in write-ahead mode lets a read-only connection read beside a
  writer. When such a database has no `-wal` and `-shm` files, the reader
  makes them, and when the reader is root SQLite gives them to the database's
  owner. A backup job run as root therefore does not shut an unprivileged
  runtime out of its sites; `TestBackupAsRootLeavesTheOwnerItsFiles` holds
  that, and CI runs it as root.
- The output of `VACUUM INTO` is not in write-ahead mode, so a backup holds
  no `-wal` or `-shm` files and is complete as plain files.

## Consequences

- Commands that open a site for writing (`export`, `import`, `fork`, `site`,
  `user`, `key`, `events prune`) are unchanged and still run the sweep on
  open. Only `backup` is safe beside a runtime that is taking uploads.
- A long-running runtime holds at most an hour of unnamed uploads, plus what
  arrived in the last minute.
- A runtime that is never restarted for backups shows what a restart used to
  hide. Watch its memory and open files over days, not hours.
- An older `pagelike backup` must still not run beside a runtime. A job that
  drops the stop must be sure which binary it runs.
