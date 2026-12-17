# When is a separate pool useful?

A build cache and a build directory solve different problems. A cache can serve an individual compilation result. Some incremental build systems also store path-dependent state. For those, a new checkout can lose work even if dependencies were downloaded only once.

## Existing options

This is a documentation review, not a head-to-head performance benchmark. Check current platform requirements before choosing.

| Tool | Best fit | What to check for independent clones |
| --- | --- | --- |
| [Warm](https://github.com/theblixguy/warm-worktrees/blob/main/GUIDE.md) | Closest general alternative. A pool for Git worktrees with saved edits, build integrations, resource controls and history. | The documented pool is associated with the main checkout. Pooled mode relies on filesystem cloning. Start here for linked worktrees on APFS. |
| [xcslot](https://github.com/ertembiyik/xcslot/blob/main/docs/how-it-works.md) | Fixed-path slots with timestamp-aware synchronization and macOS build support. | The Git common directory groups linked worktrees. Two independent clones have different common directories. |
| [AgentBuild](https://github.com/janodev/agentbuild) | Mac orchestration, leases and adapters for build tools. | Check platform requirements and the adapter's workspace policy. |
| [cargo-slots](https://github.com/fengjiachun/cargo-slots) | Limits concurrent Cargo jobs. | Scheduling alone does not synchronize a committed tree. |
| [sccache](https://github.com/mozilla/sccache) | Reuse compiler results for supported toolchains. | Can complement stable paths. Does not own a whole working directory. |
| [buildpool](https://github.com/caldrin-dev/buildpool) | Provisioning EC2 build workers. | A different deployment model and an existing project name. |

## Decision

First check whether the two jobs already share a Git common directory. Compare the resolved output of `git rev-parse --path-format=absolute --git-common-dir` locally. If they do, evaluate Warm or xcslot before adding another tool. If the build system already reuses everything that matters across directories, skip the pool.

BuildBerth targets independent clones on one machine, explicit project keys, ordinary local disks, and verifiable committed input. Its small scope trades away dirty snapshots, Xcode-specific management, remote scheduling and automatic disk budgets. It does not guarantee that every toolchain will reuse its own artifacts.

## Evaluate on your project

1. Use two independent clones at the same commit, one clean pool, the same explicit test filter, one slot and identical tooling. Preserve shared dependency caches. Record the version, job count, machine load and test count.
2. Run once from each clone. Record queue, sync, command and total time, actual executed tests, and compiler work if the build exposes it. A fresh slot is not a machine-wide cold start.
3. Switch one clone to a commit with a small code change, then back. Compare results with clean reference outputs. Confirm that deleted files are absent and unchanged files retain timestamps.
4. In a disposable pool, interrupt a build and try a concurrent checkout. Check that the lease blocks contenders, the next command runs and incomplete outputs are discarded.
5. Repeat with representative edits before extrapolating. A same-commit rerun is a best-case baseline. Do not compare different suites or extrapolate a synthetic speedup to a production project.
