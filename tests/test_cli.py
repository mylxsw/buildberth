import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

import buildberth

CLI = [sys.executable, str(Path(__file__).resolve().parents[1] / "buildberth.py")]
PYTHON = [sys.executable, "-c"]


class Cleanup(unittest.TestCase):
    @mock.patch("buildberth.time.sleep")
    @mock.patch("buildberth.os.killpg")
    def test_reap_before_probing_group(self, killpg, sleep):
        child = mock.Mock(pid=42)
        child.poll.side_effect = [None, -signal.SIGTERM]

        def probe(pid, sig):
            if sig == 0:
                if child.poll.call_count < 2:
                    raise PermissionError("unreaped group leader")
                raise ProcessLookupError

        killpg.side_effect = probe
        buildberth.stop_group(child)
        self.assertEqual(killpg.call_args_list, [mock.call(42, signal.SIGTERM), mock.call(42, 0)])
        child.wait.assert_called_once_with()

    @mock.patch("buildberth.time.sleep")
    @mock.patch("buildberth.os.killpg")
    def test_escalate_for_surviving_workers(self, killpg, sleep):
        child = mock.Mock(pid=42)
        child.poll.return_value = 0
        buildberth.stop_group(child)
        self.assertIn(mock.call(42, 0), killpg.call_args_list)
        self.assertEqual(killpg.call_args, mock.call(42, signal.SIGKILL))
        child.wait.assert_called_once_with()


class Pool(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.repo = self.base / "a"
        self.repo.mkdir()
        self.root = self.base / "cache"
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.env.update(BUILDBERTH_HOME=str(self.root), GIT_CONFIG_GLOBAL=os.devnull)
        self.args = CLI + ["run", "--project", "example", "--profile", "debug", "--keep", ".build"]
        self.git("init", "-q")
        (self.repo / "input").write_text("one")
        (self.repo / "Makefile").write_text(
            "test: .build/result\n\t@cat .build/result\n"
            ".build/result: input\n\t@mkdir -p .build; cp input $@; echo compiled\n")
        self.commit()
        self.first = self.git("rev-parse", "HEAD").strip()
        self.other = self.base / "independent"
        self.git("clone", "-q", "--no-local", ".", str(self.other))

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True)

    def commit(self):
        self.git("add", "-A")
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.invalid",
                 "commit", "-qm", "fixture\n\nCo-authored-by: OpenBot <335604065+openbotgit[bot]@users.noreply.github.com>")

    def call(self, cmd, expected=0, cwd=None, options=(), admin=False):
        argv = CLI + cmd if admin else self.args + list(options) + ["--"] + cmd
        result = subprocess.run(argv, cwd=cwd or self.repo, env=self.env, capture_output=True,
                                text=True, timeout=12)
        self.assertEqual(result.returncode, expected, result.stderr)
        return result.stdout

    def script(self, code, **kwargs):
        return self.call(PYTHON + [code], **kwargs)

    def status(self):
        return [json.loads(s) for s in self.call(["status"], admin=True).splitlines()]

    def busy(self):
        flag = self.base / "started"
        cmd = self.args + ["--"] + PYTHON + [
            "import time,pathlib,sys; pathlib.Path(sys.argv[1]).touch(); time.sleep(20)", str(flag)]
        worker = subprocess.Popen(cmd, cwd=self.repo, env=self.env, stderr=subprocess.DEVNULL)
        def finish():
            if worker.poll() is None:
                worker.terminate()
            worker.wait(timeout=5)
        self.addCleanup(finish)
        for _ in range(250):
            if flag.exists():
                return worker
            time.sleep(.02)
        self.fail("worker did not acquire a slot")

    @unittest.skipUnless(shutil.which("make"), "requires make")
    def test_independent_clones_incremental_and_rollback(self):
        self.assertEqual(self.call(["make", "test"]), "compiled\none")
        self.assertEqual(self.call(["make", "test"], cwd=self.other), "one")
        self.assertEqual(self.status()[0]["written"], 0)
        (self.repo / "input").write_text("two")
        self.commit()
        self.assertEqual(self.call(["make", "test"]), "compiled\ntwo")
        self.assertEqual(self.call(["make", "test"], cwd=self.other), "compiled\none")

    def test_frozen_tree_and_repair(self):
        script = 'import os; print(os.getcwd(), os.stat("input").st_mtime_ns, os.environ["BUILDBERTH_COMMIT"])'
        a = self.script(script)
        self.assertEqual(self.script(script, cwd=self.other), a)
        self.assertIn(self.first, a)
        self.script('open("input","w").write("bad"); open("residue","w").close()')
        self.script('import os; assert open("input").read()=="one" and not os.path.exists("residue")')
        self.assertEqual((self.repo / "input").read_text(), "one")

    def test_deleted_files_executable_and_directory_switch(self):
        (self.repo / "input").unlink()
        (self.repo / "input").mkdir()
        exe = self.repo / "input" / "a b"
        exe.write_text("two")
        exe.chmod(0o755)
        self.commit()
        self.script('assert open("input").read()=="one"', cwd=self.other)
        self.script('import os; assert os.access("input/a b", os.X_OK)')
        self.script('assert open("input").read()=="one"', options=["--ref", self.first])

    def test_dirty_and_untracked(self):
        (self.repo / "input").write_text("local")
        self.script("pass", expected=125)
        self.script('assert open("input").read()=="one"', options=["--ref", "HEAD"])
        (self.repo / "input").write_text("one")
        (self.repo / "new").touch()
        self.script("pass", expected=125)

    def test_retention_and_profile(self):
        self.script('import os; os.mkdir(".build")')
        self.script('import os; assert os.path.isdir(".build")', cwd=self.other)
        self.script('import os; assert not os.path.exists(".build")', options=["--profile", "release"])
        self.assertEqual(len(self.status()), 2)

    def test_toolchain_identity_with_stub(self):
        for name in ("swift", "xcrun"):
            tool = self.base / name
            tool.write_text('#!/bin/sh\necho "$TEST_VERSION"\n')
            tool.chmod(0o755)
        self.env["PATH"] = str(self.base) + os.pathsep + self.env["PATH"]
        for version in ("one", "one", "two"):
            self.env["TEST_VERSION"] = version
            self.script("pass", options=["--swift"])
        self.assertEqual(len(self.status()), 2)
        (self.repo / "Package.resolved").write_text("updated")
        self.commit()
        self.script("pass", options=["--swift"])
        self.assertEqual(len(self.status()), 3)

    def test_failures_and_timeout(self):
        for code, script, opts in [(7, "raise SystemExit(7)", []),
                                   (124, "import time; time.sleep(5)", ["--timeout", ".35"])]:
            self.script('import os; os.mkdir(".build"); ' + script, expected=code, options=opts)
            state = self.status()[0]
            self.assertFalse(state["clean"])
            self.assertEqual(state["exit_code"], code)
            self.script('import os; assert not os.path.exists(".build")')

    def test_lock_cancel_and_reacquire(self):
        proc = self.busy()
        self.script("pass", options=["--wait", ".1"], expected=125, cwd=self.other)
        self.assertEqual(self.call(["prune", "--days", "0", "--apply"], admin=True), "")
        self.script("pass", options=["--slots", "2", "--wait", "0"])
        self.assertEqual(len(self.status()), 2)
        proc.terminate()
        self.assertEqual(proc.wait(timeout=5), 143)
        state = next(s for s in self.status() if s["slot"] == 1)
        self.assertFalse(state["clean"])
        self.assertEqual(state["exit_code"], 143)
        self.script("pass", options=["--wait", "0"])

    def test_prune_preview_and_apply(self):
        self.script("pass")
        self.assertIn("would purge", self.call(["prune", "--days", "0"], admin=True))
        self.assertEqual(len(self.status()), 1)
        self.call(["prune", "--days", "0", "--apply"], admin=True)
        self.assertEqual(self.status(), [])
        self.script("pass")

    def test_paths(self):
        for opts in (["--keep", ".."], ["--keep", "/tmp"], ["--project", "../x"]):
            self.script("pass", options=opts, expected=2)
        self.script("pass", options=["--keep", "INPUT"], expected=125)
        self.env["BUILDBERTH_HOME"] = str(self.repo / "cache")
        self.script("pass", expected=125)
        self.assertFalse((self.repo / "cache").exists())

    def test_symlinks(self):
        self.script('import os; os.remove("input"); os.symlink("..","input"); os.symlink("..",".build")')
        self.script('import os; assert not os.path.lexists(".build") and open("input").read()=="one"')
        (self.repo / "link").symlink_to("input")
        self.commit()
        self.script("pass", expected=125)


if __name__ == "__main__":
    unittest.main()
