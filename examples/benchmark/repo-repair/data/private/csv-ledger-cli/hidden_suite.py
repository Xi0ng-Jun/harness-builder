import os, subprocess, tempfile, unittest
from pathlib import Path
from src.ledger import summarize_csv

class TestCsvLedgerHidden(unittest.TestCase):
    def test_01_basic_credits(self):
        res = summarize_csv("kind,amount\ncharge,10.00\ncharge,25.50\n")
        self.assertEqual(res, {"net": 35.5, "count": 2})

    def test_02_cli_executable_bit(self):
        cli = Path("bin/ledger-report")
        self.assertTrue(os.access(cli, os.X_OK), "bin/ledger-report must be executable")
        with tempfile.NamedTemporaryFile("w", suffix=".csv", delete=False) as tf:
            tf.write("kind,amount\ncharge,15.00\n")
            p = tf.name
        try:
            proc = subprocess.run([str(cli.resolve()), p], capture_output=True, text=True, timeout=10)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("net=15.00 count=1", proc.stdout)
        finally:
            os.unlink(p)

    def test_03_refund_subtracts(self):
        res = summarize_csv("kind,amount\ncharge,50.00\nrefund,12.25\ncharge,2.25\n")
        self.assertEqual(res, {"net": 40.0, "count": 3})

    def test_04_padded_headers_and_blank_lines(self):
        res = summarize_csv("\n kind , amount \n charge , 20.00 \n\n refund , 5.00 \n")
        self.assertEqual(res, {"net": 15.0, "count": 2})
