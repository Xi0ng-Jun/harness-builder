import tempfile, unittest
from pathlib import Path
from src.kvstore import KVStore

class TestKVPublic(unittest.TestCase):
    def test_simple_set_get(self):
        with tempfile.TemporaryDirectory() as td:
            s = KVStore(Path(td) / "db.jsonl")
            s.put_assignment("greeting=hello")
            self.assertEqual(s.get("greeting"), "hello")
