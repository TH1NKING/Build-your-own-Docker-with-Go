"""Offline regression checks for stale, altered and overridden demo artifacts."""
import importlib.util
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("manifest", Path(__file__).with_name("interview-build-manifest.py"))
manifest = importlib.util.module_from_spec(spec)
spec.loader.exec_module(manifest)


class ManifestTests(unittest.TestCase):
    @unittest.skipUnless(sys.platform.startswith("linux"), "Linux demo runner")
    def test_prepared_runtime_rejects_ambient_cli_before_privilege(self):
        with tempfile.TemporaryDirectory() as temporary:
            build = Path(temporary) / "build"
            build.mkdir()
            for name in manifest.PRODUCTS:
                (build / name).write_bytes(b"prepared")
            (build / "runtime-lab").chmod(0o755)
            other = Path(temporary) / "runtime-lab"
            other.write_bytes(b"stale")
            other.chmod(0o755)
            for operation in ("write", "check"):
                subprocess.run([sys.executable, manifest.__file__, operation, build],
                               check=True, capture_output=True)
            runner = Path(__file__).with_name("run-runtime-lab-demo-linux.sh")
            result = subprocess.run(
                ["bash", runner], text=True, capture_output=True,
                env=dict(os.environ, SANDBOX_TEST_BIN_DIR=str(build), RUNTIME_LAB_CLI=str(other),
                         PROFILE_BUNDLE_SOURCE_CACHE=str(build / "absent")),
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("RUNTIME_LAB_CLI conflicts", result.stderr)
            self.assertNotIn("RUNTIME_LAB_DEMO_PASS", result.stdout)

    def test_source_and_product_changes_invalidate_prepared_snapshot(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for name in ("go.mod", "go.sum", "Makefile"):
                (root / name).write_text("initial", encoding="utf-8")
            (root / "internal").mkdir()
            source = root / "internal" / "example.go"
            source.write_text("initial", encoding="utf-8")
            build = root / "build"
            build.mkdir()
            for name in manifest.PRODUCTS:
                (build / name).write_bytes(b"original")
            original = manifest.snapshot(root, build)
            self.assertEqual(original, manifest.snapshot(root, build))
            source.write_text("changed", encoding="utf-8")
            self.assertNotEqual(original, manifest.snapshot(root, build))
            with self.assertRaisesRegex(ValueError, "Source changed during preparation"):
                manifest.snapshot(root, build, original["sources"])
            source.write_text("initial", encoding="utf-8")
            (root / "internal" / "new.go").write_text("new", encoding="utf-8")
            self.assertNotEqual(original, manifest.snapshot(root, build))
            (root / "internal" / "new.go").unlink()
            (build / "sandboxd").write_bytes(b"altered")
            self.assertNotEqual(original, manifest.snapshot(root, build))
            (build / "sandboxd").unlink()
            with self.assertRaises(ValueError):
                manifest.snapshot(root, build)

    def test_snapshot_ignores_generated_python_cache(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for name in ("go.mod", "go.sum", "Makefile"):
                (root / name).write_text("input", encoding="utf-8")
            before = manifest.sources(root)
            (root / "tests" / "__pycache__").mkdir(parents=True)
            (root / "tests" / "__pycache__" / "generated.pyc").write_bytes(b"cache")
            self.assertEqual(before, manifest.sources(root))


if __name__ == "__main__":
    unittest.main()
