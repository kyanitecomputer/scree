# Scree

A small storage engine for raw flash, in Go. It keeps keys and logs on a NOR chip without
an operating system or a filesystem underneath, and survives losing power at any moment.
[Cairn](https://github.com/kyanitecomputer/cairn) stores its settings and accounts in it.

> **Experimental.** The on-flash format still changes, and an older volume then has to be
> formatted again.

## Use it

```go
dev, err := blkdev.NewNOR(flash) // your chip, as a driver.NORFlash
if err != nil {
	return err
}
store, err := scree.Mount(dev, scree.MountOptions{})
if errors.Is(err, scree.ErrNotFormatted) {
	// Mount never formats by itself. Call scree.Format, then mount again.
}
if err != nil {
	return err
}
defer store.Close()

ns, err := store.CreateNamespace("boot")
if err != nil {
	return err
}
if err := store.PutMeta(ns, "hostname", []byte("bmc-1")); err != nil { // a key
	return err
}
_, err = store.Append(ns, &scree.Entry{Subject: "log", Payload: []byte("up")}) // a log entry
```

```sh
go get src.kyanite.computer/scree
```

## What to expect

- **Power loss is safe.** The tests cut the power at the program and erase steps of a
  scenario and compare the remounted volume with a model.
- **Damage is found.** Records have checksums, every write is read back, and `Verify`
  checks a whole volume.
- **Deleted is not erased.** Old values stay on the flash until the journal has been
  compacted twice. Call `EraseDeleted` after removing a secret.
- **Small data only.** Everything live must fit in half of the journal and is held in
  memory while mounted.
- **NOR only.** There is an interface for NAND, but no support yet. Encryption and
  authentication don't exist yet either.

[docs/status.md](docs/status.md) has the full list of what works and what is missing.

## NATS JetStream

`jetstream/` is a separate module that lets a NATS server keep its streams in Scree. It is
incomplete: stream limits are not enforced, and consumer state stays in memory.

It needs `server.RegisterStreamStoreProvider`, which only
[our nats-server fork](https://github.com/kyanitecomputer/nats-server) has. Copy the `replace` line from
`jetstream/go.mod` into your own `go.mod`, since Go ignores those of dependencies. To
build against a local checkout of the fork, use an uncommitted `go.work`:

```sh
go work init . ./jetstream
go work edit -replace github.com/nats-io/nats-server/v2=../nats-server
```

## Test it

```sh
go test ./...
(cd jetstream && go test ./...)
```

## Contributing

The [contributing guide](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md) applies to all Kyanite repositories.
Working with an LLM? [AGENTS.md](AGENTS.md) is written for it, and
[Using LLMs](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md#using-llms) has the
rules. Please report vulnerabilities [in private](https://github.com/kyanitecomputer/.github/blob/main/SECURITY.md).

## License

[Apache-2.0](LICENSE-APACHE) or [MIT](LICENSE-MIT), at your option.
