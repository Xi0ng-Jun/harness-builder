import unittest
from src.ledger import summarize_csv

class TestSmoke(unittest.TestCase):
    def test_single_credit(self):
        self.assertEqual(summarize_csv("kind,amount\ncharge,12.50\n"), {"net": 12.5, "count": 1})
