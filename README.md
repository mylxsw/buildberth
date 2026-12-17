# BuildBerth

Run a committed revision in a stable local workspace, even when each job starts in a fresh clone.

BuildBerth keeps the paths your compiler remembers. Give trusted clones the same project name and build profile, and they can reuse incremental output without sharing a checkout. Each job gets an exclusive slot and runs its own command.

**One binary per platform · macOS and Linux · Intel and Arm64 · no daemon**

## Install

With Go 1.23 or newer, install the CLI into your Go bin directory.

~~~sh
go install github.com/mylxsw/buildberth@latest
~~~

Or build from a checkout and copy the resulting executable to a machine with the same OS and architecture.

~~~sh
CGO_ENABLED=0 go build -trimpath -o buildberth .
./buildberth --help
~~~

At runtime you need Git and the tools your build command uses. Choose a local filesystem with advisory file locking. Run only trusted code under a single user account. BuildBerth is not a sandbox.

## Your first build

Run this from a clean checkout of a project whose build writes to a top-level directory named `out`.

~~~sh
buildberth run --project editor --profile debug --keep out -- make test
~~~

Run it again from another clone. The default single slot has the same absolute path. Unchanged inputs keep their timestamps, the previous successful build’s `out/` stays in place, and `make test` runs again.

~~~text
Clone A at 3b710cd ─┐
                    ├── editor / debug ── slot 1 ── src/ + out/
Clone B at e5af102 ─┘                       ↑
                                one writer at a time
~~~

For a Swift package, include toolchain and SDK information in the pool key and keep the package build directory.

~~~sh
buildberth run --project editor --profile swift-debug --swift --keep .build \
  --slots 2 --wait 120 --timeout 900 -- swift test --filter ParserTests
~~~

## How a run works

1. **Pin the input.** BuildBerth resolves a Git commit before waiting for a slot. A dirty checkout stops the run by default. Use `--ref HEAD` to deliberately ignore local edits, or `--ref <sha>` to select an exact commit.
2. **Lease a slot.** Project, profile, OS, architecture and retention list identify a pool. Use distinct project names for unrelated code and change the profile whenever incompatible flags, dependencies or environments change. All callers should agree on the number of slots.
3. **Refresh the files.** Only committed file bytes and executable bits are copied. Edited or missing inputs are repaired. Untracked outputs outside the retention list are removed at the next sync. The caller’s working tree remains untouched.
4. **Run the command.** Arguments after `--` are passed directly. The working directory is the slot’s source root. The environment includes `BUILDBERTH_COMMIT`. Use relative paths and foreground commands.
5. **Record the result.** Standard output belongs to the command. Standard error includes a start line and a final JSON record with the commit, slot, file counts, queue time, sync time, command time, total time and exit code. Capture it alongside the actual test output. File counts measure synchronization, not compiler cache hits.

### Options

| Option | Behavior |
| --- | --- |
| `--keep NAME` | Retain a top-level output directory after success. Repeat for additional directories. Never retain inputs, secrets or test results. |
| `--slots N` | Try up to N slots in this pool, from 1 through 32. Defaults to 1. Each additional slot starts with its own empty cache. |
| `--wait SECONDS` | Wait up to 300 seconds by default. Use 0 to fail immediately when busy. |
| `--timeout SECONDS` | Limit command execution. Defaults to 0, which disables the deadline. |
| `--swift` | Add the Swift path and version, root manifest and resolution file, SDK settings and selected build environment values to the key. |

## Manage storage

Use a private storage directory outside your repositories. The default is `~/.buildberth/pools-v1`. Set `BUILDBERTH_HOME` to an absolute path to change the parent directory. Existing v1 slots remain usable with matching inputs and settings.

~~~sh
buildberth status
buildberth prune --days 30
buildberth prune --days 30 --apply
~~~

Status prints the last record for each slot as JSON lines. A false `clean` value can mean a running, interrupted or failed job. Preview cleanup before applying it. Pruning skips locked slots and keeps the lock files intact.

## Recovery and boundaries

- Command exit codes pass through. Setup or lease failures return 125, timeouts return 124, and interrupted commands return 128 plus the signal number. A missing final record means the run is incomplete.
- After a failed or interrupted build, the next sync drops retained outputs in that slot. Do not detach workers or run background services. Check for orphaned processes after a forced kill.
- Snapshots exclude Git metadata, uncommitted changes and ignored files. They do not expand large-file pointers or run checkout filters. Symlinks, submodules, non-UTF-8 paths and ambiguous case or Unicode names are unsupported.
- Reuse depends on your build system tracking its inputs. Verify a change and a rollback against clean reference results before adopting a profile. Compare identical test selections and actual execution counts when measuring performance.

## Development

Run `go test .` to exercise temporary Git repositories, concurrency, cancellation and recovery. Run `make dist` to create self-contained archives and checksums for both platforms. Builds are local and do not publish anything.

[MIT license](LICENSE)
