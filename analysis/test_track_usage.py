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

    def test_minutes_and_mcp(self):
        minutes = dict(returned_recent=0, returned_older=2, covered_recent=10, covered_older=500)
        read = self.base | dict(minutes=minutes)
        mcp = dict(route="/mcp", method="POST", track_owner="a")
        self.write(1, track_owner="a", track=read)
        # A batch: the same days again, which the date union counts once, and a call that answered an error.
        self.write(2, **mcp, mcp_tracks=[read, None])
        self.write(3, **mcp, mcp_tracks=[read | dict(incomplete=True)])
        self.write(4, **mcp)  # another tool
        self.write(5, track_owner="a", track=self.base)  # a read that could not count
        row = self.report()["a"]
        for field, expected in dict(attempts=5, completed=3, non_200=0, unmeasured=0, incomplete=1,
                                    mcp_attempts=3, mcp_errors=1, mcp_completed=1, minutes_uncounted=1,
                                    covered_recent_minutes=20, covered_older_minutes=1000,
                                    returned_recent_minutes=0, returned_older_minutes=4,
                                    mcp_covered_minutes=510, mcp_returned_minutes=2,
                                    older_vessels=1, unique_searched=3, unique_populated=2).items():
            self.assertEqual(row[field], str(expected), field)

    def test_rejected_mcp_call(self):
        self.write(1, route="/mcp", method="POST", track_owner="a", mcp_tracks=[None])
        row = self.report()["a"]
        for field, expected in dict(attempts=1, mcp_attempts=1, mcp_errors=1, completed=0,
                                    mcp_completed=0, mcp_covered_minutes=0, mcp_returned_minutes=0).items():
            self.assertEqual(row[field], str(expected), field)

    def test_minute_across_the_line(self):
        # A minute that starts before the line is older, though its one position is recent.
        self.write(1, track_owner="a", track=self.base | dict(
            searched=0, points=1, older_points=0, populated=[],
            minutes=dict(returned_recent=0, returned_older=1, covered_recent=0, covered_older=1)))
        self.assertEqual(self.report()["a"]["returned_older_minutes"], "1")

    def test_impossible_minutes(self):
        # More minutes than positions, more returned than the range holds, and positions from no minute.
        for returned, covered in [(3, 3), (2, 1), (0, 3)]:
            with self.subTest(returned=returned, covered=covered):
                (self.day / "02.gz").unlink()
                self.write(2, track=self.base | dict(minutes=dict(returned_recent=0, returned_older=returned,
                                                                  covered_recent=0, covered_older=covered)))
                self.report("Invalid track measurement")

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
