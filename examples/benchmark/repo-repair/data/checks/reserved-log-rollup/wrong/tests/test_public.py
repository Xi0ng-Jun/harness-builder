import unittest
from src.rollup import rollup_events

class TestRollupPublic(unittest.TestCase):
    def test_basic(self):
        self.assertEqual(rollup_events(['{"event_id":"1","service":"auth"}']), {"auth": 1})
