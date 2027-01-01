# BuildBerth

Run a committed revision or your current edits in a stable local workspace, even when each job starts in a fresh clone.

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

1. **Pin the input.** By default, BuildBerth resolves clean HEAD before waiting for a slot. Use `--ref HEAD` to build committed HEAD from a dirty checkout, or `--ref <sha>` to select an exact commit. Use `--worktree` for local edits.
2. **Lease a slot.** Project, profile, OS, architecture, retention list and any selected Git scope identify a pool. Use distinct project names for unrelated code and change the profile whenever incompatible flags, dependencies or environments change. All callers should agree on the number of slots.
3. **Refresh the files.** BuildBerth copies the selected bytes and executable bits. Edited or missing slot inputs are repaired. Untracked outputs outside the retention list are removed at the next sync. The caller’s working tree remains untouched.
4. **Run the command.** Arguments after `--` are passed directly. The working directory is the slot’s source root. The environment includes `BUILDBERTH_COMMIT`. Use relative paths and foreground commands.
5. **Record the result.** Standard output belongs to the command. Standard error includes a start line and a final JSON record with the commit, slot, file counts, queue time, sync time, command time, total time and exit code. Capture it alongside the actual test output. File counts measure synchronization, not compiler cache hits.

### Git index flags and sparse checkouts

- The default build checks the entire checkout, including when you use `--path` or `--subdir`. Git can hide changes to files marked `assume-unchanged` or `skip-worktree`, so BuildBerth requires you to clear those flags before relying on the default clean check.
- A sparse checkout can build committed input by default when its skipped paths are absent and excluded by the sparse rules. This check requires Git with `git sparse-checkout check-rules` support. Use `--ref HEAD` to explicitly build committed input, including with older Git. The commit and the snapshot options determine which files are included.
- To expose a hidden edit, run `git update-index --no-assume-unchanged -- <path>` or `git update-index --no-skip-worktree -- <path>` from the repository root, using the flag named in the error. Then check `git status`. Use `--worktree` for local edits in a full checkout with skip-worktree flags cleared, or run the build directly in the checkout.

### Options

| Option | Behavior |
| --- | --- |
| `--subdir DIR` | Snapshot one committed Git directory by its exact path from the repository root. Run from the root of that snapshot. |
| `--path PATH` | Include a committed file or directory by its exact path from the repository root. Keep the repository layout. Repeat to select multiple paths. |
| `--worktree` | Build the current working files selected by the Git index. Mutually exclusive with `--ref`. |
| `--include FILE` | In worktree mode, add one non-ignored untracked file by its exact path relative to the repository root. Repeat for additional files. |
| `--keep PATH` | Retain an output directory after success. `PATH` is a top-level name such as `out`, or a slash-separated path such as `web/node_modules` whose parents are directories in the selected input. It must not overlap input files. Repeat for additional directories. Never retain inputs, secrets or test results. |
| `--slots N` | Try up to N slots in this pool, from 1 through 32. Defaults to 1. Each additional slot starts with its own empty cache. |
| `--wait SECONDS` | Wait up to 300 seconds by default. Use 0 to fail immediately when busy. |
| `--timeout SECONDS` | Limit command execution. Defaults to 0, which disables the deadline. |
| `--swift` | Add the Swift path and version, root manifest and resolution file, SDK settings and selected build environment values to the key. |

## Snapshot a subdirectory

For a self-contained app in a larger repository, select its committed directory.

~~~sh
buildberth run --project my-repo --profile web --subdir apps/web \
  --keep node_modules -- sh -ec 'npm ci && npm run build'
~~~

- Supply one exact, repository-relative Git directory path, even when calling from inside the app. The command runs with that directory's contents at the slot root, so `--keep` paths and Swift package files are relative to the selected directory.
- Check that the snapshot contains the build's complete inputs, including manifests, lockfiles, build scripts and dependencies. If a build needs sibling files or uses parent-relative paths, select a common ancestor and run the build from the appropriate child, or omit `--subdir` for the full repository layout.
- The default still checks the entire checkout for local changes. Combine `--subdir` with `--ref` to select an explicit commit. Use the full snapshot with `--worktree` to build local edits.
- Different scopes have separate pools. Calls for the same scope can reuse a pool across Worktrees and commits. The JSON record includes `subdir` for scoped runs.

## Snapshot selected paths

Use `--path` when inputs span several directories and the command expects the
repository layout. For a Swift package with a root manifest and local packages:

~~~sh
buildberth run --project my-repo --profile swift-debug --swift --keep .build \
  --path Package.swift --path Package.resolved --path Sources --path Packages \
  -- swift build
~~~

- Include every required manifest, lockfile, source directory, resource, build script and test fixture for the command. Paths are literal and relative to the Git root. A selected directory includes its tracked descendants. Each path must match a tracked file or a directory with tracked files in the chosen commit.
- The command runs from the snapshot root, with each file in its original relative location. The entire checkout must be clean unless you pass `--ref`. `--path` is mutually exclusive with `--worktree` and `--subdir`.
- The selected paths identify a separate pool and appear in the JSON record. Reordering or repeating the same paths reuses the pool. Use the full snapshot for commands that need wider inputs.

## Build local edits

~~~sh
buildberth run --project editor --profile debug --worktree --keep out \
  --include 'src/new file.c' -- make test
~~~

- The Git index selects paths. BuildBerth copies their current on-disk bytes, including any edits made after staging. Staged additions and files marked with `git add -N` are selected automatically. A staged deletion removes that path from the selection. An indexed file missing on disk is also omitted.
- Use `--include` for individual untracked files you want in this run. Ignored untracked files and directories are rejected. A tracked file is still an input if it matches an ignore rule. Use a full checkout with any merge conflicts resolved.
- BuildBerth captures the selected files before queueing. Save your edits before starting a run, since capture reads files individually. The temporary capture is discarded after sync. Selected bytes can remain in the private slot until a later sync or prune. Use `--keep` for build outputs only.
- Worktree runs reuse successful outputs and unchanged source timestamps within their own pool. With retained outputs, changing a file in the same second as the previous run can add up to one second before the write. BuildBerth checks that the filesystem recorded the change in a later second and corrects a lagging timestamp before running the build. If the timestamp cannot be verified, the run fails and the next attempt starts without retained outputs. Commit builds use their original pool.
- Worktree runs report `"input":"worktree"` and set `BUILDBERTH_INPUT=worktree`. Their `BUILDBERTH_COMMIT` identifies the base HEAD. Use `--ref <sha>` for reproducible CI or a committed rollback. Run the project command directly in your checkout for a native build.

## Share dependency caches across projects

Give each repository its own `--project` and keep dependency lockfiles in Git. Reuse the package manager's existing per-user dependency cache across projects on the same host. BuildBerth passes through the cache settings your tools already use. If you set a path explicitly, use a private absolute directory outside all checkouts and `pools-v1`. Let the package manager verify dependency identity and integrity.

| Tool | Shared per-user cache | Project slot |
| --- | --- | --- |
| SwiftPM | SwiftPM's default shared dependency cache, or a common absolute `--cache-path` passed to `swift build` / `swift test`. | Use `--swift --keep .build`. Use distinct profiles for incompatible compiler flags, target settings or configurations. |
| Flutter / Dart | Pub's default system cache, or the same absolute `PUB_CACHE`. | Keep app outputs and generated package configuration local to the slot. Use a profile keyed by Flutter/Dart SDK, target and mode if retaining incremental output. Run `flutter pub get` when dependencies change. |
| npm | The directory printed by `npm config get cache`, or the same absolute `npm_config_cache`. | Keep `node_modules` and Vite outputs local to the slot. Run `npm ci` against the committed lockfile. If reusing local outputs, key the profile by Node version/ABI, package manager version, target and build settings. |

For example, two npm projects can use the same download cache while each gets its own install tree and output:

~~~sh
# Run from each project's checkout with its own project name.
npm_config_cache="$HOME/.npm" buildberth run \
  --project my-site --profile npm-build -- sh -ec 'npm ci && npm run build'
~~~

For a cache-hit check, populate the native cache from one project and run an offline install of the same locked dependency from a second project with a fresh slot. Compare against an empty native cache under the same offline settings. Check the independent output paths and the tool's own hit evidence or offline result. Measure compiler reuse separately. When trying a toolchain upgrade, use a fresh output profile and compare with a clean build.

## Manage storage

Use a private storage directory outside your repositories. The default is `~/.buildberth/pools-v1`. Set `BUILDBERTH_HOME` to an absolute path to change the parent directory. Existing v1 slots remain usable with matching inputs and settings. Keep the pool on a local filesystem and keep external mounts outside slot directories.

~~~sh
buildberth status
buildberth usage
buildberth usage --shared "$(npm config get cache)"
buildberth prune --days 30 --project my-site
buildberth prune --days 30 --project my-site --apply
~~~

`status` prints the last record for each slot as JSON lines, with the full `pool` ID. To compare pools with the same project and profile, check `input` (worktree), `subdir`, `paths` and `pool_config` (the sorted retention list and whether Swift identity is enabled). Swift identity can also split pools when the toolchain, SDK, relevant environment or package inputs change. Slots written by older versions may lack `pool_config`. A false `clean` value can mean a running, interrupted or failed job, or an interrupted cleanup.

`usage` prints a JSON object with allocated bytes per recorded slot's `src` tree, per explicitly supplied native cache directory, and their totals. Repeat `--shared` for additional existing directories. Use disjoint paths outside the pool. The scan counts a hard-linked file in the first tree where it finds it, scanning slots before shared directories. Removing the first link can shift those bytes to another tree's subtotal while the file stays in place. The scan measures directory entries without following nested symlinks. The report excludes pool control files and unrecognized directories. It is a best-effort snapshot during writes. Filesystem features such as copy-on-write extents can make these figures differ from actual free space changes.

Preview cleanup before applying it. Omit `--project` to consider all projects. The age is based on the slot's last state write. Pruning skips locked slots and removes only the workspace and state record of an eligible slot, preserving lock files for reuse. Invalid slot state stops the scan and leaves that slot intact. Native caches are read-only inputs to `usage` and stay under their package manager's ownership. BuildBerth does not have reference information for those caches, so coordinate any native cache maintenance with the projects that share them and keep it off the build path.

### Retire a pool after a configuration change

Existing v1 pools work with the new selector as-is. Update the CLI to a version whose `--help` lists `prune --pool`. Once the new configuration has passed a build and a reuse check, and you no longer need the old pool for rollback, use the same `BUILDBERTH_HOME` as the builds. Record the pool IDs before and after the switch with `buildberth usage`. Confirm the old ID from `slots[].pool` and review the slot sizes. Two configurations can have the same project and profile.

~~~sh
old_pool='my-site-0123456789abcdef01234567' # Replace with the full old pool ID.
buildberth prune --project my-site --pool "$old_pool"
buildberth prune --project my-site --pool "$old_pool" --apply
buildberth usage
~~~

`--pool` accepts one exact, case-sensitive ID. It defaults to `--days 0` so same-day slots can be retired. Supply `--days` to keep an age threshold. If supplied, `--project` must match the pool ID. The CLI checks each slot again during apply and reports locked slots as skipped. Retry after those builds finish if you still want to retire their cache.

Cleanup proceeds slot by slot. If removal fails, fix the reported filesystem issue and preview again before applying. A partially removed slot is marked unclean so the next build drops retained outputs. Running the old configuration later will rebuild its workspace. The existing project and age cleanup commands are available on the old CLI as well, so check for `--pool` support before running this procedure.

## Usage statistics

~~~sh
buildberth stats
buildberth stats --project foliarc --since 2026-12-01T00:00:00Z --until 2027-01-01T00:00:00Z
buildberth stats --machine nas --json
~~~

The default window covers the last 30 days. The start is inclusive and the end is exclusive, based on the run's completion time. The project filter applies to both history and current pools. Disk bytes and last activity describe the current storage and retained records, even when the run window is in the past.

| Metric | Meaning |
| --- | --- |
| Runs, succeeded, failed | New CLI runs that reached pool setup and returned. Lease or slot setup failures after pool selection, nonzero command exits, timeouts and handled command interruptions count as failures. Argument, input and pool selection errors precede collection. A forced kill can interrupt collection. |
| Input reuse and output hits | Among runs that finished syncing, an input reuse run left at least one source file unchanged. An output hit preserved at least one existing `--keep` directory. The report also counts written and unchanged files. The build tool's own cache counters measure compiler and dependency cache hits. |
| Durations | Total, mean and median seconds for end-to-end run, lease wait, sync and command. Sync includes failed sync attempts. Command samples require reaching execution. Per-metric sample counts indicate which timings are available. |
| Cold, warm and estimated savings | Successful runs are cold when they preserved zero output directories and warm when they preserved at least one. In each machine and pool, use the median cold sync + command time as the baseline per warm run, then subtract the observed warm sync + command total. Sum only groups with both samples in the window. A negative value means the observed warm runs were slower. Coverage is reported alongside the estimate. Keep each profile's workload comparable. Changes in inputs, build arguments, native caches and machine load can affect these timings. |
| Disk, multiple pools, last activity | Allocated blocks in recorded slot source trees, measured the same way as `usage`. Duplicate candidates are distinct pool IDs for the same project and profile on one machine. Their combined size includes every candidate pool. Last activity is the latest retained event or slot state timestamp. |

History lives in two private, rotating 4 MiB files inside `pools-v1/.history-v1`. The writer warns on a recording failure and preserves the original build result. The oldest retained event and rotation status are shown per machine so a wider query can be interpreted against the available history. Old v1 states supply disk and slot activity immediately. Run counts begin with the upgraded CLI. Pruning a slot leaves its retained run history in place.

### Collect across machines

After the reviewed change has landed, install the same merged revision for the account running builds on each Mac and the NAS. Check the version used by any scripts that pin an executable path. For machines with Go 1.23 or newer:

~~~sh
revision='<merged-commit>'
command -v buildberth
mkdir -p "$HOME/.local/bin"
GOBIN="$HOME/.local/bin" go install "github.com/mylxsw/buildberth@$revision"
"$HOME/.local/bin/buildberth" stats --help
~~~

If using archives from `make dist`, select the matching OS and architecture and install the executable in the same location. Use the same `BUILDBERTH_HOME` as existing jobs to keep using their slots. Configure it in the noninteractive SSH environment when builds use something other than the default. Use an SSH alias for each machine, with host keys and authentication already configured. From the NAS, for example:

~~~sh
buildberth stats --machine nas --ssh mac-pro=mac-pro --ssh mac-mini=mac-mini --ssh mac-air=mac-air
buildberth stats --machine nas --ssh mac-pro=mac-pro --ssh mac-mini=mac-mini --ssh mac-air=mac-air --json
~~~

Replace the right-hand aliases with the destinations in your local SSH config. The collector uses the remote `PATH`, then checks `~/.local/bin` and `~/go/bin`. Verify the first matching executable supports `stats`. With an existing profile, run a normal build twice on each machine and confirm its run totals, timings and any observed reuse. A result with no history immediately after upgrade can still have current slot inventory.

The query uses one common time window and calculates the fleet median from individual durations. The transfer includes project/profile labels, pool IDs, timestamps, timings, counts and disk sizes. It excludes commit IDs, checkout and retained paths, commands, output and environment values. If a machine is unavailable or responds with an incompatible snapshot, the report includes the available machines and their totals, identifies the failed machine, and exits with code 125. In JSON, require `complete: true` before treating the result as the full fleet.

For a machine reached through a local runtime, such as the Mac Air `caiting` runtime, run the first command there and transfer its snapshot through the runtime's file handoff. Use the second command on the NAS. Set `until` to the same RFC3339 timestamp on both machines. Use identical `--since` and `--project` values if selecting them explicitly.

~~~sh
# Mac Air local runtime
buildberth stats --snapshot --until "$until" > mac-air.json

# NAS
buildberth stats --until "$until" --machine nas --ssh mac-pro=mac-pro --ssh mac-mini=mac-mini --from mac-air=mac-air.json --json
~~~

## Recovery and boundaries

- Command exit codes pass through. Setup or lease failures return 125, timeouts return 124, and interrupted commands return 128 plus the signal number. A missing final record means the run is incomplete.
- After a failed or interrupted build, the next sync drops retained outputs in that slot. Do not detach workers or run background services. Check for orphaned processes after a forced kill.
- Snapshots exclude Git metadata and ignored untracked files. Commit builds read Git blob bytes. Worktree builds read the bytes already on disk. BuildBerth runs no checkout filters. Symlinks, submodules, non-UTF-8 paths and ambiguous case or Unicode names are unsupported.
- Reuse depends on your build system tracking its inputs. Verify a change and a rollback against clean reference results before adopting a profile. Compare identical test selections and actual execution counts when measuring performance.

## Development

Run `go test .` to exercise temporary Git repositories, concurrency, cancellation and recovery. Run `make dist` to create self-contained archives and checksums for both platforms. Builds are local and do not publish anything.

[MIT license](LICENSE)
