# dirverify

A fast, cross-platform directory integrity verifier. Generates a manifest of file hashes and verifies that a copied directory is bit-for-bit identical to the source.

## How it works

`dirverify` hashes every file in a directory using [xxHash64](https://github.com/Cyan4973/xxHash) and writes the results to a `dir.verify` manifest. Copy the manifest alongside your data, then run `verify` on the destination to detect missing, corrupted, or extra files.

## Installation

```sh
go install github.com/Abdulkhalek-1/dirverify@latest
```

Or download a pre-built binary from the [releases page](https://github.com/Abdulkhalek-1/dirverify/releases).

## Usage

```
dirverify generate <dir>   Hash all files and write <dir>/dir.verify
dirverify verify   <dir>   Check files against the existing dir.verify
dirverify inspect  <dir>   Print the contents of dir.verify
```

### Workflow

```sh
# On the source machine — after copying is done:
dirverify generate /data/project

# On the destination machine — to check the copy:
dirverify verify /data/project
```

### Output statuses

| Status      | Meaning                        |
|-------------|--------------------------------|
| `OK`        | File matches the manifest      |
| `CORRUPTED` | Hash mismatch                  |
| `MISSING`   | File absent on destination     |
| `EXTRA`     | File not listed in manifest    |

## Files

| File                  | Purpose                                              |
|-----------------------|------------------------------------------------------|
| `dir.verify`          | Manifest — **copy this with your data**              |
| `dir.verify.cache`    | Local speed-up cache for `generate` — do **not** copy |

Paths in the manifest use forward slashes for cross-platform compatibility.

## Features

- xxHash64 — extremely fast non-cryptographic hash
- Parallel hashing with a worker pool sized to `min(CPU*4, 32)`
- Incremental cache: unchanged files (same mtime + size) skip rehashing
- Progress bar with throughput and ETA
- Cross-platform: Linux, macOS, Windows

## License

MIT
