# Scree

Scree is an experimental Go flash filesystem/store aimed at backing NATS JetStream on bare-metal or embedded flash devices.

Part of the [Kyanite](https://github.com/kyanitecomputer) stack.

> **Status:** experimental — expect breaking changes.

## Current capabilities

- Formats and mounts a Scree volume on a logical block device. `Mount` never formats: it reports `ErrNotFormatted` for blank flash and `ErrCorrupt` for a damaged volume, and the caller decides whether to call `Format`.
- Stores redundant superblocks and master nodes, with fallback when a copy is damaged. A read error of a master node fails `Mount` instead, since the other node may name an older journal. A compaction writes both nodes, and the first write after a mount restores a copy that is missing or damaged, before anything else; `Verify` reports it until then.
- Uses an append-only journal with CRC-protected records.
- Replays journal state after remount, including after an interrupted append: previous entries remain readable, and the next write compacts the journal, which drops the torn unit.
- Skips a damaged journal record and reports it in `Stats`.
- Reads back every program, since NOR flash can ignore one without an error, and fails the write if the flash does not hold it.
- Compacts the journal when it is full: the live state is written into the second of two journal regions and the master node switches to it, so a power loss at any step leaves the old journal. A write that adds data leaves an eighth of the journal free, so that removing data still works on a full store, and a sixteenth more is never taken by live data, so that a compaction always frees that much.
- Keeps removed and replaced values on the flash until the journal has compacted twice. `EraseDeleted` erases them at once, at the cost of erasing both journal regions, with the store usable in between; call it after removing a secret, and again if it did not return without an error.
- Survives power loss at any program or erase step, also during `Format`: the power-cut tests cut every flash operation of a scenario at several points and check the remounted content against a model.
- Supports NOR flash through `blkdev.NewNOR` and the `driver.NORFlash` interface.
- Provides an in-memory NOR flash implementation for tests under `internal/testflash`.
- Manages named namespaces:
  - create, lookup, list, and delete namespaces
  - persist namespace changes across remounts
- Stores entries in namespaces:
  - append subject/header/payload/timestamp records
  - auto-assign monotonically increasing sequence numbers
  - load by sequence
  - load by subject occurrence
  - report first and last sequence numbers
- Supports retention operations:
  - remove one entry
  - purge a namespace
  - purge entries up to a sequence
  - set the last sequence, which skips sequences ahead or truncates the entries after it
  - persist removals and purges across remounts
- Stores namespace metadata with put/get/delete operations. Putting the value a key already has and deleting a missing key write nothing.
- Supports read-only mounts that reject write operations.
- Is safe for concurrent use; `Close` syncs the device and ends the store.
- Verifies persistent metadata, reports journal units without a valid record, and optionally decodes every journal record.
- Includes a preliminary NATS JetStream stream-store adapter that can store, skip, load (also by wildcard or sublist), remove, purge, compact, truncate, and report stream and per-subject state.

## Not yet complete

- Free-space accounting is static after format. Compaction erases a whole journal region in one call, which takes seconds on a large region of NOR flash.
- The on-flash format is not stable until a tagged release. Volumes written by an older layout, such as the single journal region, are refused with `ErrUnsupportedFormat` and must be formatted again.
- Entries currently live in the journal and are rebuilt into memory on mount.
- The live state, with the space kept free, must fit in half of the journal area; writes return `ErrNoSpace` when it does not.
- Authentication is not implemented yet: `Format` refuses `EnableAuth`, and `Mount` refuses volumes flagged as authenticated.
- NAND support is defined at the driver interface level but does not have a block-device adapter yet.
- The JetStream adapter is partial: it does not enforce stream limits (messages, bytes, age, per subject) or discard policies, refuses streams with per-message TTL, lists at most 65536 interior deletes in the stream state (the count is exact), consumer state stays in memory, the sourcing state of messages is not tracked, snapshots fail, encoded stream state and utilization are not reported, and subject queries walk the stream's entries. Each stream mounts its own device.

## Packages

- `scree`: core format, mount, namespace, entry, metadata, retention, verification, and recovery logic.
- `blkdev`: logical block-device abstraction and NOR adapter.
- `driver`: flash driver interfaces and geometry validation.
- `jetstream`: NATS JetStream storage-provider adapter, in its own module so the core does not depend on NATS.
- `internal/testflash`: in-memory flash devices used by tests.

## Development

Run the test suites of both modules with:

```sh
go test ./...
(cd jetstream && go test ./...)
```

The adapter needs `server.RegisterStreamStoreProvider`, which only the
[kyanitecomputer/nats-server](https://github.com/kyanitecomputer/nats-server)
fork has. `jetstream/go.mod` replaces `github.com/nats-io/nats-server/v2` with
a commit of the fork; a module that imports the adapter needs the same
`replace`, since Go ignores the replacements of dependencies. To build against
a local checkout of the fork, use an uncommitted `go.work`:

```sh
go work init . ./jetstream
go work edit -replace github.com/nats-io/nats-server/v2=../nats-server
```

## Contributing

See the org-wide [CONTRIBUTING guide](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md).
Contributions are dual-licensed.

## Security

See the org-wide [SECURITY policy](https://github.com/kyanitecomputer/.github/blob/main/SECURITY.md).

## License

Dual-licensed under either of Apache-2.0 ([LICENSE-APACHE](LICENSE-APACHE)) or
MIT ([LICENSE-MIT](LICENSE-MIT)) at your option.
