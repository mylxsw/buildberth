# BuildBerth

Give short-lived Git clones a stable place to build. BuildBerth runs a command against a pinned commit in a local directory that can keep compiler outputs between jobs. It needs Python 3.10+, Git and a local POSIX filesystem with advisory file locks. No daemon or special copy-on-write filesystem required.

**Experimental.** Use trusted repositories and commands on the same machine under one account. This tool runs code with your permissions. It is not a sandbox.

~~~text
clone A @ abc  ─┐                     ┌─ slot 1  src/ + .build/
                ├─ project + profile ─┤
clone B @ def  ─┘                     └─ slot 2  src/ + .build/  (optional)
~~~

## Try it

Clone this repository outside your project. Run the script from inside a Git checkout. No Python packages are required.

~~~sh
git clone https://github.com/mylxsw/buildberth.git "$HOME/buildberth"
cd /path/to/your/swift-package
python3 "$HOME/buildberth/buildberth.py" run --project widget --profile debug \
  --swift --keep .build -- swift test --filter ParserTests
~~~

Repeat in a second clone of the same project using the same project name and profile. The default single slot has the same absolute path in both runs. Unchanged tracked files retain timestamps. The test command always runs, even for an identical commit. For a non-Swift project, omit `--swift` and specify your own compatible profile.

~~~sh
python3 "$HOME/buildberth/buildberth.py" run --project engine --profile rust-stable-debug \
  --keep target --slots 2 --wait 120 --timeout 900 -- cargo test parser
~~~

Optional local install with `python3 -m pip install .` in a virtual environment gives you the `buildberth` command.

## What runs

1. By default a dirty checkout is rejected. Commit your work locally, or pass `--ref HEAD` or a specific revision to deliberately ignore edits. Git resolves the commit before queueing. Only committed blob bytes and executable bits are copied. No Git metadata, ignored files, clean/smudge filters or LFS expansion. Symlinks, submodules and ambiguous case or Unicode names are rejected.
2. All callers must agree on a project ID and a profile. Use distinct IDs for unrelated repositories. Each pool key includes the OS, architecture, exact profile and retention list. `--swift` adds Swift path and version, root package manifest and resolution file, selected environment settings, and on macOS the SDK path and version. Change the profile for other relevant flags, SDKs, environment or compiler changes.
3. The first free slot is locked. Set the same `--slots` on each caller. Limits apply per pool, not machine-wide. The default queue deadline is 300 seconds. No FIFO guarantee.
4. Before each run the slot is reconciled with the commit. Only specified top-level output directories survive a previous success. Repeat `--keep` as needed. Never retain source directories, credentials, reports or test results. Untracked files are removed on the **next** sync. An unsuccessful or interrupted run invalidates retained directories on that slot's next use.
5. The command runs in the slot with `BUILDBERTH_COMMIT` set. Arguments are passed directly, with no shell interpolation. Use foreground commands, relative paths and a build system that tracks its inputs correctly. Do not run background services, detach processes or edit the managed directory. The snapshot isolates edits in the original checkout, not edits made by the command itself.

The command's standard output is untouched. Standard error includes a start line and a final JSON record with the commit, slot number, sync counts, timing in seconds and exit code. Archive that record with the actual test output. Counts describe file synchronization, **not** compiler cache hits. Treat missing records as incomplete. An interrupted coordinator can leave an incomplete state. Check for orphaned processes before reusing a slot after a forced kill.

## Operations

~~~sh
python3 "$HOME/buildberth/buildberth.py" status
python3 "$HOME/buildberth/buildberth.py" prune --days 30
# Review candidates before applying. Active locks are skipped.
python3 "$HOME/buildberth/buildberth.py" prune --days 30 --apply
~~~

State lives under `~/.buildberth/pools-v1`. Set `BUILDBERTH_HOME` to an absolute private directory outside your repositories to relocate it. The pool contains source code and persistent outputs. Keep its permissions private. Status prints the latest state per slot. A false `clean` value means running, interrupted or failed. It is not a live process check. Pruning is explicit and removes idle slot contents while preserving lock files. It has no automatic schedule.

The command exit code is propagated. BuildBerth uses 125 for setup or lease failures, 124 for command timeout, and 128 plus signal number for interrupted commands. The default command timeout is disabled. Subprocesses that detach from their process group or drop the inherited lock descriptor can outlive forced termination.

## Choose a tool

If your agents use linked worktrees, start with [Warm](https://github.com/theblixguy/warm-worktrees) or [xcslot](https://github.com/ertembiyik/xcslot). Read the [alternatives and evaluation protocol](docs/research.md) for the narrower use case here.

## Development

Run `python3 -m unittest discover -s tests -v`. The tests use temporary Git repositories. The incremental example requires Make. For changes to lifecycle or caching, include a regression test and the exact operating system and toolchain used. Keep private paths, environment values and logs out of public reports.

[MIT license](LICENSE)
