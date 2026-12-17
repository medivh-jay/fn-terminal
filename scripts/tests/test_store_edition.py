"""The store edition packages its own non-root lifecycle and privilege."""

import json
import os
import pathlib
import shutil
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


class StoreEditionTests(unittest.TestCase):
    def stage(self, root, edition):
        result = subprocess.run(
            ["bash", "scripts/package.sh", "amd64", edition],
            cwd=root,
            env=dict(os.environ, FNTERMINAL_STAGE_ONLY="1"),
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        stages = sorted((root / "build").glob("fpk-amd64.*"), key=os.path.getmtime)
        return stages[-1]

    def test_store_stage_runs_as_package_user_without_root_lifecycle(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            for name in ["scripts", "app", "cmd", "config", "wizard", "store", "configs"]:
                shutil.copytree(ROOT / name, root / name)
            for name in ["ICON.PNG", "ICON_256.PNG", "manifest", "manifest.arm64"]:
                shutil.copy2(ROOT / name, root / name)
            (root / "build").mkdir()
            binary = ROOT / "build/fn-terminal-linux-amd64"
            for suffix in ["", "-store"]:
                shutil.copy2(binary, root / f"build/fn-terminal-linux-amd64{suffix}")

            store = self.stage(root, "store")
            for path in [store / "config/privilege", store / "app/config/privilege"]:
                self.assertEqual(json.loads(path.read_text())["defaults"]["run-as"], "package")
            for hook in (store / "cmd").iterdir():
                text = hook.read_text()
                self.assertEqual(text, (root / "store/cmd" / hook.name).read_text())
                self.assertNotIn("PAYLOAD PINS", text)
                self.assertNotIn("ROOT TRUST PREFLIGHT", text)

            standard = self.stage(root, "standard")
            privilege = json.loads((standard / "config/privilege").read_text())
            self.assertEqual(privilege["defaults"]["run-as"], "root")
            self.assertIn(
                "FNTERMINAL_PAYLOAD_PINS=(\n  '", (standard / "cmd/install_callback").read_text()
            )

            # Each edition's checks refuse the other edition's privilege.
            for stage, edition in [(store, "standard"), (standard, "store")]:
                result = subprocess.run(
                    ["python3", "scripts/check_package.py", str(stage), edition],
                    cwd=root,
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("run-as", result.stderr)

    def test_store_lifecycle_scripts_embed_the_current_common_block(self):
        common = (ROOT / "store/lifecycle_common.sh").read_text()
        for hook in (ROOT / "store/cmd").iterdir():
            text = hook.read_text()
            if "# BEGIN STORE LIFECYCLE COMMON\n" in text:
                self.assertIn(
                    "# BEGIN STORE LIFECYCLE COMMON\n" + common + "# END STORE LIFECYCLE COMMON\n",
                    text,
                )
            subprocess.run(["bash", "-n", str(hook)], check=True)
            self.assertTrue(os.access(hook, os.X_OK), hook)


if __name__ == "__main__":
    unittest.main()
