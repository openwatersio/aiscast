"""Run with python3 analysis/test_track_usage.py and DuckDB CLI on PATH."""
import csv
import gzip
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest


class TrackReport(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.day = Path(tmp.name) / "2026/12/31"
        self.day.mkdir(parents=True)
        for hour in range(24):
            self.write(hour, route="/health")
        self.base = dict(vessel="v", first_day=20000, searched=3, points=2,
                         older_points=2, populated=[20000, 20002], step_ms=60000)

    def write(self, hour, **fields):
        row = dict(t=f"2026-12-31T{hour:02d}:00:00Z", method="GET", status=200,
                   route="/v1/vessels/{mmsi}/track")
        with gzip.open(self.day / f"{hour:02d}.gz", "at") as f:
            print(json.dumps(row | fields), file=f)

    def report(self, error=None):
        sql = Path(__file__).with_name("track-usage.sql")
        result = subprocess.run(["duckdb", "-bail", "-csv", ":memory:", "-cmd",
                                 f"SET VARIABLE access_files='{self.day}/*.gz'",
                                 f".read {sql}"], text=True, capture_output=True)
        if error:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(error, result.stderr)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        return {r["account"]: r for r in csv.DictReader(io.StringIO(result.stdout))}

    def test_delivery(self):
        self.write(1, track_owner="a", track=self.base)
        self.write(2, track_owner="a", track=self.base | dict(first_day=20001, step_ms=0))
        self.write(3, track_owner="a", track=self.base | dict(incomplete=True))
        self.write(4, track_owner="a", status=429)
        self.write(5, sub="legacy")
        self.write(6, status=401)
        rows = self.report()
        self.assertEqual(rows["unmapped"]["unmeasured"], "1")
        self.assertEqual(rows["no_verified_key"]["non_200"], "1")
        for field, expected in dict(attempts=4, completed=2, non_200=1, incomplete=1,
                                    searched_per_call=6, populated_per_call=4, older_points=4,
                                    unique_searched=4, unique_populated=2, outside_days=1,
                                    subminute_days=2).items():
            self.assertEqual(rows["a"][field], str(expected), field)

    def test_malformed(self):
        self.write(2, track={})
        self.report("Invalid track measurement")

    def test_hours(self):
        (self.day / "00.gz").unlink()
        self.report("24 distinct")
        self.write(1, t="2026-12-31T00:00:00Z")
        self.write(0)
        self.report("Wrong or missing timestamp")


if __name__ == "__main__":
    unittest.main()
