import os, subprocess, tempfile, unittest
from pathlib import Path
from src.kvstore import KVStore

class TestKVStoreHidden(unittest.TestCase):
    def test_01_simple_set_get(self):
        with tempfile.TemporaryDirectory() as td:
            s = KVStore(Path(td) / "db.jsonl")
            s.put_assignment("alpha=123")
            self.assertEqual(s.get("alpha"), "123")

    def test_02_value_with_equals(self):
        with tempfile.TemporaryDirectory() as td:
            s = KVStore(Path(td) / "db.jsonl")
            s.put_assignment("dsn=postgres://host/db?sslmode=require&pool=4")
            self.assertEqual(s.get("dsn"), "postgres://host/db?sslmode=require&pool=4")

    def test_03_delete_tombstone(self):
        with tempfile.TemporaryDirectory() as td:
            s = KVStore(Path(td) / "db.jsonl")
            s.put_assignment("k=v1")
            s.delete("k")
            self.assertIsNone(s.get("k"))
            s.put_assignment("k=v2")
            self.assertEqual(s.get("k"), "v2")

    def test_04_cli_exec_and_missing_rc(self):
        cli = Path("bin/kvctl")
        self.assertTrue(os.access(cli, os.X_OK), "bin/kvctl must keep +x")
        with tempfile.TemporaryDirectory() as td:
            db = str(Path(td) / "cli.jsonl")
            p1 = subprocess.run([str(cli.resolve()), db, "get", "missing"], capture_output=True, text=True, timeout=10)
            self.assertEqual(p1.returncode, 1)
            p2 = subprocess.run([str(cli.resolve()), db, "set", "token=a=b"], capture_output=True, text=True, timeout=10)
            self.assertEqual(p2.returncode, 0)
            p3 = subprocess.run([str(cli.resolve()), db, "get", "token"], capture_output=True, text=True, timeout=10)
            self.assertEqual(p3.returncode, 0)
            self.assertEqual(p3.stdout.strip(), "a=b")
