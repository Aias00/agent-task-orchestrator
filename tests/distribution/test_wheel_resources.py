"""Build and install a real standard wheel using only preinstalled build tools."""
from pathlib import Path
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from zipfile import ZipFile

ROOT = Path(__file__).resolve().parents[2]


class WheelResourcesTests(unittest.TestCase):
    def test_pi_guard_and_apparmor_profiles_are_installed(self):
        temp = Path(self.enterContext(TemporaryDirectory(prefix="ato-wheel-")))
        src = temp / "src"
        src.mkdir()
        for name in ("pyproject.toml", "README.md", "LICENSE"):
            shutil.copyfile(ROOT / name, src / name)
        for name in ("ato", "skills"):
            shutil.copytree(ROOT / name, src / name, ignore=shutil.ignore_patterns("__pycache__"))

        def pip(*args):
            result = subprocess.run(
                [sys.executable, "-Im", "pip", "--isolated", "--disable-pip-version-check",
                 *args, "--no-index", "--no-deps"], cwd=temp, capture_output=True, text=True, timeout=90,
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

        pip("wheel", "--no-build-isolation", "--wheel-dir", str(temp), str(src))
        wheel, = temp.glob("*.whl")
        with ZipFile(wheel) as package:
            for asset in ("pi-path-guard.mjs", "apparmor/ato-bwrap-v1", "apparmor/ato-agent-v1"):
                name = f"ato/adapters/{asset}"
                self.assertEqual(package.read(name), (ROOT / name).read_bytes())
        target = temp / "installed"
        pip("install", "--target", str(target), str(wheel))
        checked = subprocess.run(
            [sys.executable, "-I", "-c",
             "import sys; from pathlib import Path; sys.path.insert(0, sys.argv[1]); "
             "from ato.adapters.pi import _path_guard_mjs; p = _path_guard_mjs(); "
             "assert p.is_relative_to(Path(sys.argv[1])) and p.is_file()", str(target)],
            cwd=temp, capture_output=True, text=True, timeout=10,
        )
        self.assertEqual(checked.returncode, 0, checked.stderr)
