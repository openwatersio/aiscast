import io
import json
from pathlib import Path
import runpy
import unittest

station = runpy.run_path(str(Path(__file__).with_name("archive-delay.py")))["station"]


class StationTests(unittest.TestCase):
    def test_mixed_mqtt_hours(self):
        def record(mark="", **fields):
            msg = {"nmea": ["!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11"], **fields}
            return "2027-01-02T12:00:00Z\tstation:s" + mark + "\t" + json.dumps({"msgs": [msg]}) + "\n"

        raw = record(" published") + record() + record(rxtime="20270102120000.125000001")
        rows = list(station(io.StringIO(raw)))
        self.assertEqual(len(rows), 2)
        self.assertIsNone(rows[0][1])
        self.assertIsNotNone(rows[0][2])
        self.assertEqual(rows[1][1], rows[1][0] + 0.125)

    def test_bad_messages_do_not_end_the_hour(self):
        sentence = "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11"
        valid = {"nmea": [sentence], "rxuxtime": 123}
        msgs = [valid, None, {"nmea": [None]}, {"nmea": ["!AIVDM,1,1,,B,1,0*14"]}]
        msgs.extend({"nmea": [sentence], "rxuxtime": "bad", "rxtime": t}
                    for t in [123, "2027010212345", "20270102120000.1e3", "20270102120000."])
        msgs.extend({"nmea": [bad], "rxuxtime": 456} for bad in (
            sentence.replace("14e", "14!"), sentence.replace("*11", "*00"), sentence.replace(",0*11", ",7*16")))
        msgs.append(valid)
        raw = "2027-01-02T12:00:00Z\tstation:s\t" + json.dumps({"msgs": msgs})
        rows = list(station(io.StringIO(raw)))
        self.assertEqual([up for _, up, k in rows if k], [123, None, None, None, None, 123])

    def test_invalid_nmea_between_publications(self):
        header = "2027-01-02T12:00:00Z\tstation:s published\t"
        sentence = "!AIVDM,1,1,,B,14eGkT002lo<6sfL22EC<2Qn080A,0*11"
        lines = [sentence, r"\abc", sentence.replace("14e", "14 "), "\\c:xyz*00\\" + sentence, sentence]
        rows = list(station(io.StringIO("".join(header + line + "\n" for line in lines))))
        self.assertEqual([up for _, up, k in rows if k], [None, None, None])
