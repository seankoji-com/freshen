import os
from pathlib import Path
import plistlib
import runpy
import tempfile
import unittest
from unittest.mock import patch


generate = runpy.run_path(str(Path(__file__).with_name("fleet-launchd.py")))["generate"]


class LaunchAgentTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.link = self.home / "freshen"
        self.link.symlink_to("/bin/sh")
        self.output = self.home / "agents"
        env = patch.dict(os.environ, {"HOME": str(self.home)}, clear=True)
        env.start()
        self.addCleanup(env.stop)

    @patch("os.geteuid", return_value=501)
    def test_generation(self, _uid):
        generate(self.link, self.output)
        for mode in ("supervise", "refresh"):
            file = self.output / f"com.fleety.{mode}.plist"
            plan = plistlib.loads(file.read_bytes())
            self.assertEqual(plan["ProgramArguments"], [str(self.link), "fleet", mode])
            paths = plan["EnvironmentVariables"]["PATH"].split(os.pathsep)
            self.assertEqual(paths[:2], ["/usr/bin", "/bin"])
            self.assertTrue(all(Path(path).is_dir() for path in paths))
            self.assertEqual(file.stat().st_mode & 0o077, 0)
        with self.assertRaises(FileExistsError):
            generate(self.link, self.output)

    @patch("os.geteuid", return_value=501)
    def test_refusals(self, _uid):
        with self.assertRaises(SystemExit):
            generate(self.home / "missing", self.output)
        with patch.dict(os.environ, {"SUDO_USER": "someone"}), self.assertRaises(SystemExit):
            generate(self.link, self.output)
        self.output.symlink_to(self.home)
        with self.assertRaises(FileExistsError):
            generate(self.link, self.output)
        self.assertFalse(list(self.home.glob("*.plist")))
