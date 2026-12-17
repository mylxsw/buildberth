"""BuildBerth: disposable Git inputs, persistent local build directories."""
import argparse
import contextlib
import fcntl
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unicodedata


class Error(Exception):
    pass


def git(*args):
    return subprocess.check_output(["git", "--no-replace-objects", *args])


def snapshot(ref):
    # Pin the tree before queueing. No checkout, stash or changes to the index.
    commit = git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}").strip().decode()
    if not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", commit):
        raise Error("unexpected Git object ID")
    records = git("ls-tree", "--full-tree", "-rz", commit)
    tree = {}
    names = {}
    for line in records.split(b"\0"):
        if not line:
            continue
        meta, raw = line.split(b"\t", 1)
        mode, kind, oid = meta.decode().split()
        if kind != "blob" or mode not in ("100644", "100755"):
            raise Error(f"unsupported Git entry (symlink or submodule): {raw!r}")
        parent = tree
        parts = os.fsdecode(raw).split("/")
        for i, name in enumerate(parts):
            if name.casefold() in ("", ".", "..", ".git"):
                raise Error(f"unsupported Git path: {raw!r}")
            # Reject ambiguous input even when the caller is on a case-sensitive disk.
            key = (id(parent), canonical(name))
            if names.setdefault(key, name) != name:
                raise Error(f"case or normalization collision: {raw!r}")
            if i + 1 == len(parts):
                parent[name] = (oid, mode == "100755")
            else:
                parent = parent.setdefault(name, {})
    return commit, tree


def canonical(name):
    return unicodedata.normalize("NFD", name).casefold()


def matches(path, oid, executable):
    info = path.stat()
    if (info.st_mode & 0o777) != (0o755 if executable else 0o644):
        return False
    digest = hashlib.new("sha1" if len(oid) == 40 else "sha256")
    digest.update(f"blob {info.st_size}\0".encode())
    with path.open("rb") as source:
        for block in iter(lambda: source.read(131072), b""):
            digest.update(block)
    return digest.hexdigest() == oid


def write_blob(reader, path, oid, executable):
    reader.stdin.write(oid.encode() + b"\n")
    reader.stdin.flush()
    header = reader.stdout.readline().split()
    if len(header) != 3 or header[:2] != [oid.encode(), b"blob"]:
        raise Error(f"cannot read blob {oid}")
    size = int(header[2])
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        while size:
            chunk = reader.stdout.read(min(size, 131072))
            if not chunk:
                raise Error("short read from git cat-file")
            tmp.write(chunk)
            size -= len(chunk)
    if reader.stdout.read(1) != b"\n":
        raise Error("invalid git cat-file response")
    os.chmod(tmp.name, 0o755 if executable else 0o644)
    os.replace(tmp.name, path)


def remove(path):
    if path.is_symlink() or not path.is_dir():
        path.unlink()
    else:
        shutil.rmtree(path)


def sync(directory, tree, reader, stats, keep=()):
    # Never follow an old output symlink, including one named like a retained cache.
    for path in directory.iterdir():
        item = tree.get(path.name)
        if not path.is_symlink():
            if path.name in keep and path.is_dir():
                continue
            if isinstance(item, dict) and path.is_dir():
                continue
            if isinstance(item, tuple) and path.is_file():
                continue
        remove(path)
        stats["removed"] += 1
    for name, value in tree.items():
        path = directory / name
        if isinstance(value, dict):
            path.mkdir(exist_ok=True)
            sync(path, value, reader, stats)
        elif path.exists() and matches(path, *value):
            stats["unchanged"] += 1
        else:
            write_blob(reader, path, *value)
            stats["written"] += 1


def owned_dir(path):
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    if path.is_symlink() or not path.is_dir() or path.stat().st_uid != os.getuid():
        raise Error(f"expected an owned directory: {path}")
    if path.stat().st_mode & 0o022:
        raise Error(f"directory writable by other users: {path}")


def pool_root():
    root = Path(os.environ.get("BUILDBERTH_HOME", "~/.buildberth")).expanduser()
    if not root.is_absolute() or root.is_symlink():
        raise Error("use a dedicated absolute path for BUILDBERTH_HOME")
    return root.resolve() / "pools-v1"


def pool_path(args, tree):
    identity = [args.project, args.profile, platform.system(), platform.machine(), sorted(args.keep)]
    if args.swift:
        identity.extend([shutil.which("swift"), subprocess.check_output(
            ["swift", "--version"], text=True), tree.get("Package.swift"), tree.get("Package.resolved")])
        if platform.system() == "Darwin":
            for option in ("--show-sdk-path", "--show-sdk-version"):
                identity.append(subprocess.check_output(["xcrun", option], text=True))
        identity.append([os.environ.get(k) for k in
                         ("SDKROOT", "DEVELOPER_DIR", "TOOLCHAINS", "MACOSX_DEPLOYMENT_TARGET")])
    key = hashlib.sha256(json.dumps(identity).encode()).hexdigest()[:24]
    return pool_root() / (args.project + "-" + key)


@contextlib.contextmanager
def lease(pool, slots, wait):
    deadline = time.monotonic() + wait
    owned_dir(pool.parent)
    owned_dir(pool)
    while True:
        for index in range(slots):
            slot = pool / str(index + 1)
            owned_dir(slot)
            fd = os.open(slot / "lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
            with os.fdopen(fd, "r+b") as lock:
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    continue
                yield slot, lock
                return
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise Error("no free slot before wait deadline")
        time.sleep(min(remaining, 0.1))


def stop_group(child):
    # A foreground command can leave workers writing into the next build.
    with contextlib.suppress(ProcessLookupError):
        os.killpg(child.pid, signal.SIGTERM)
        for _ in range(20):
            time.sleep(0.05)
            # On macOS a group containing only an unreaped leader can give
            # EPERM for signal 0. Reap it before probing for surviving workers.
            if child.poll() is not None:
                os.killpg(child.pid, 0)
        os.killpg(child.pid, signal.SIGKILL)
    child.wait()


def execute(command, cwd, lock, commit, timeout):
    interrupted = []
    def cancel(signum, frame):
        interrupted.append(signum)

    previous = {sig: signal.signal(sig, cancel) for sig in
                (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)}
    child = None
    try:
        env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        env.update(PWD=str(cwd), BUILDBERTH_COMMIT=commit)
        # If the coordinator dies, the foreground process still holds the lease.
        child = subprocess.Popen(command, cwd=cwd, env=env, start_new_session=True,
                                 pass_fds=(lock.fileno(),))
        deadline = time.monotonic() + timeout if timeout else math.inf
        while not interrupted and time.monotonic() < deadline:
            try:
                code = child.wait(timeout=0.1)
                return code if code >= 0 else 128 - code
            except subprocess.TimeoutExpired:
                pass
        return 128 + interrupted[0] if interrupted else 124
    finally:
        try:
            if child is not None:
                stop_group(child)
        finally:
            for sig, handler in previous.items():
                signal.signal(sig, handler)


def prune(days, apply):
    """Remove only idle slot contents. Never replace a lock inode."""
    cutoff = time.time() - 86400 * days
    root = pool_root()
    for marker in sorted(root.glob("*/*/state.json")):
        slot = marker.parent
        if (any(p.is_symlink() for p in (root, slot.parent, slot, marker)) or
                not re.fullmatch(r"[A-Za-z0-9_.-]+-[0-9a-f]{24}", slot.parent.name) or
                not slot.name.isdigit()):
            continue
        fd = os.open(slot / "lock", os.O_RDWR | os.O_NOFOLLOW)
        with os.fdopen(fd, "r+b"):
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                continue
            if not marker.exists() or marker.stat().st_mtime > cutoff:
                continue
            if json.loads(marker.read_text()).get("format") != 1:
                continue
            if apply:
                src = slot / "src"
                if src.exists() or src.is_symlink():
                    remove(src)
                marker.unlink()
            print("purged" if apply else "would purge", slot.parent.name, slot.name)
    return 0


def run(args):
    started = time.monotonic()
    if args.ref is None and git("--no-optional-locks", "status", "--porcelain"):
        raise Error("dirty checkout: commit first or use --ref HEAD to ignore edits")
    commit, tree = snapshot(args.ref or "HEAD")
    if set(map(canonical, args.keep)) & set(map(canonical, tree)):
        raise Error("retained paths overlap committed input")
    pool = pool_path(args, tree)
    repo = Path(os.fsdecode(git("rev-parse", "--show-toplevel").rstrip(b"\n"))).resolve()
    if pool.is_relative_to(repo) or repo.is_relative_to(pool):
        raise Error("build storage and source checkout must be separate")
    queued = time.monotonic()
    with lease(pool, args.slots, args.wait) as (slot, lock):
        acquired = time.monotonic()
        src = slot / "src"
        marker = slot / "state.json"
        if marker.is_symlink() or (src.exists() and not marker.is_file()):
            raise Error("refusing unmanaged slot")
        prior = json.loads(marker.read_text()) if marker.exists() else {}
        if prior and prior.get("format") != 1:
            raise Error("invalid slot state")
        if src.is_symlink():
            raise Error("slot source is a symlink")
        keep = args.keep if prior.get("clean") else []
        stats = dict(format=1, project=args.project, profile=args.profile, commit=commit,
                     slot=int(slot.name), clean=False, unchanged=0, written=0, removed=0,
                     wait_s=round(acquired - queued, 3), previous=prior.get("commit"))
        def record():
            with tempfile.NamedTemporaryFile("w", dir=slot, delete=False) as tmp:
                json.dump(stats, tmp, sort_keys=True)
            os.replace(tmp.name, marker)

        record()
        owned_dir(src)
        with subprocess.Popen(["git", "--no-replace-objects", "cat-file", "--batch"],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as reader:
            sync(src, tree, reader, stats, keep)
            reader.stdin.close()
            if reader.wait() != 0:
                raise Error("git cat-file failed")
        ready = time.monotonic()
        stats["sync_s"] = round(ready - acquired, 3)
        print(f"buildberth: {commit} slot={slot.name} written={stats['written']} "
              f"unchanged={stats['unchanged']}", file=sys.stderr, flush=True)
        code = execute(args.command, src, lock, commit, args.timeout)
        stats.update(exit_code=code, clean=(code == 0),
                     command_s=round(time.monotonic() - ready, 3),
                     total_s=round(time.monotonic() - started, 3))
        record()
        print(json.dumps(stats, sort_keys=True), file=sys.stderr)
        return code


def label(value):
    if not re.fullmatch(r"[A-Za-z0-9_.-]{1,96}", value) or value in (".", "..", ".git"):
        raise argparse.ArgumentTypeError("use a simple name, not a path")
    return value


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    sub = cli.add_subparsers(dest="action", required=True)
    build = sub.add_parser("run", help="build a Git commit from the current repository")
    build.add_argument("--project", type=label, required=True, help="shared ID for trusted clones")
    build.add_argument("--profile", type=label, required=True, help="toolchain and configuration key")
    build.add_argument("--ref", help="build this commit, ignoring local edits (default: clean HEAD)")
    build.add_argument("--swift", action="store_true", help="key by Swift version, package and SDK")
    build.add_argument("--keep", type=label, action="append", default=[], help="retain a top-level cache directory")
    build.add_argument("--slots", type=int, default=1, help="number of eligible directories (default: 1)")
    build.add_argument("--wait", type=float, default=300, help="seconds to wait for a slot")
    build.add_argument("--timeout", type=float, default=0, help="command timeout in seconds (0 disables)")
    build.add_argument("command", nargs=argparse.REMAINDER)
    sub.add_parser("status", help="list slot states as JSON lines")
    gc = sub.add_parser("prune", help="preview cleanup of idle slots")
    gc.add_argument("--days", type=int, default=30)
    gc.add_argument("--apply", action="store_true", help="delete the listed idle data")
    args = cli.parse_args()
    try:
        if args.action == "prune":
            if args.days < 0:
                cli.error("days cannot be negative")
            return prune(args.days, args.apply)
        if args.action == "status":
            for path in sorted(pool_root().glob("*/*/state.json")):
                if not path.is_symlink():
                    print(json.dumps(json.loads(path.read_text()), sort_keys=True))
            return 0
        if args.command[:1] != ["--"] or len(args.command) < 2:
            cli.error("supply -- followed by a command")
        args.command = args.command[1:]
        if not 1 <= args.slots <= 32 or not all(
                math.isfinite(n) and n >= 0 for n in (args.wait, args.timeout)):
            cli.error("use 1..32 slots and finite, nonnegative times")
        return run(args)
    except (OSError, Error, ValueError, subprocess.CalledProcessError) as exc:
        print(f"buildberth: {exc}", file=sys.stderr)
        return 125
    except KeyboardInterrupt:
        return 130


if __name__ == "__main__":
    sys.exit(main())
