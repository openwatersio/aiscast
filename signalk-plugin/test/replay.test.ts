import { describe, expect, it } from "vitest";
import { rmcTime, tagged, tagTime, xorChecksum } from "../src/nmea.js";
import { OwnShip } from "../src/ownship.js";
import { playingRecording, ReplayFilter, STALE_AFTER } from "../src/replay.js";
import { fakeApp } from "./fake-app.js";

const VDM = "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23";
const PART1 = "!AIVDM,2,1,3,A,53HOI:02@GCdI77;?@1@E=B1HE=<Dh0000000016<Pj::4000D0PC52CClQ@,0*09";
const PART2 = "!AIVDM,2,2,3,A,00000000000,2*27";
const NOW = Date.UTC(2026, 11, 29, 16, 0, 0);
const MIN = 60_000;
const ROLLOVER = 1024 * 7 * 86_400_000;

const sentence = (body: string) => `$${body}*${xorChecksum(body)}`;
const two = (n: number) => String(n).padStart(2, "0");
function rmc(time: number, status = "A"): string {
  const d = new Date(time);
  const hms = `${two(d.getUTCHours())}${two(d.getUTCMinutes())}${two(d.getUTCSeconds())}.00`;
  const date = `${two(d.getUTCDate())}${two(d.getUTCMonth() + 1)}${two(d.getUTCFullYear() % 100)}`;
  return sentence(`GPRMC,${hms},${status},5310.81307,N,00525.70385,E,0.1,286.5,${date},,,A`);
}
const withTag = (tag: string, s: string) => `\\${tag}*${xorChecksum(tag)}\\${s}`;

describe("sentence times", () => {
  it("reads a TAG time in seconds, milliseconds, or microseconds", () => {
    for (const v of [1_700_000_000, 1_700_000_000_000, 1_700_000_000_000_000]) {
      expect(tagTime(withTag(`s:x,c:${v}`, VDM))).toBe(1_700_000_000_000);
    }
    expect(tagTime(withTag("s:abc:1", VDM))).toBeNull();
    expect(tagTime(VDM)).toBeNull();
    expect(tagTime(withTag("c:1700000000x", VDM))).toBeNull();
    expect(tagTime(withTag("c:1700000000.125", VDM))).toBe(1_700_000_000_125);
  });

  it("reads the date of an RMC with a valid fix only", () => {
    expect(rmcTime(rmc(NOW))).toBe(NOW);
    expect(rmcTime(rmc(NOW, "V"))).toBeNull();
    expect(rmcTime(rmc(NOW).replace(/\*..$/, "*00"))).toBeNull();
    expect(rmcTime(VDM)).toBeNull();
    const at = (time: string, date: string) => rmcTime(sentence(`GPRMC,${time},A,5310.8,N,00525.7,E,0.1,286.5,${date},,,A`));
    expect(at("163318", "291226")).toBe(Date.UTC(2026, 11, 29, 16, 33, 18));
    for (const [time, date] of [["163318", "011326"], ["163318", "310219"], ["163318", "000000"], ["253318", "291226"], ["163318x", "291226"]]) {
      expect(at(time, date)).toBeNull();
    }
  });

  it("gives a TAG block without a time the time the sentence was heard", () => {
    expect(tagged(withTag("s:rx1", VDM), NOW)).toBe(withTag(`s:rx1,c:${NOW}`, VDM));
    expect(tagged(withTag("s:rx1,c:0", VDM), NOW)).toBe(withTag(`s:rx1,c:${NOW}`, VDM));
    expect(tagged(withTag("c:00", VDM), NOW)).toBe(withTag(`c:${NOW}`, VDM));
    for (const zero of ["c:0.0", "c:0.", "c:00.000"]) {
      expect(tagged(withTag(`s:rx1,${zero}`, VDM), NOW)).toBe(withTag(`s:rx1,c:${NOW}`, VDM));
    }
    for (const set of ["c:0.5", "c:1700000000.0"]) expect(tagged(withTag(set, VDM), NOW)).toBe(withTag(set, VDM));
    const twice = `\\s:rx1*${xorChecksum("s:rx1")}*extra\\${VDM}`;
    for (const damaged of [withTag("c:1700000000x", VDM), `\\s:rx1*00\\${VDM}`, `\\s:rx1\\${VDM}`, twice]) {
      expect(tagged(damaged, NOW)).toBe(damaged);
    }
  });
});

describe("replay filter", () => {
  it("holds a sentence whose TAG time is more than a few minutes old", () => {
    const f = new ReplayFilter();
    expect(f.holds(tagged(VDM, NOW - STALE_AFTER), NOW)).toBe(false);
    expect(f.holds(tagged(VDM, NOW + 60 * MIN), NOW)).toBe(false); // this computer's clock may be behind
    expect(f.holds(tagged(VDM, NOW - STALE_AFTER - 1), NOW)).toBe(true);
    expect(f.held).toEqual({ time: NOW - STALE_AFTER - 1, at: NOW });
  });

  it("dates untagged AIS by the GPS sentences beside it, until a current date arrives", () => {
    const f = new ReplayFilter();
    expect(f.holds(VDM, NOW)).toBe(false); // nothing dates it
    f.hear(rmc(Date.UTC(2012, 5, 18, 16, 33, 18)), NOW);
    expect(f.holds(VDM, NOW)).toBe(true);
    expect(f.holds(VDM, NOW + 60 * MIN)).toBe(true); // a log's GPS sentences can be far apart
    expect(f.holds(tagged(VDM, NOW), NOW)).toBe(false); // its own time outranks the GPS
    f.hear(rmc(NOW + 61 * MIN), NOW + 61 * MIN);
    expect(f.holds(VDM, NOW + 61 * MIN)).toBe(false);
  });

  it("lets a current GPS outrank a second one with an old date, while it keeps reporting", () => {
    const f = new ReplayFilter();
    f.hear(rmc(NOW), NOW);
    f.hear(rmc(Date.UTC(2014, 7, 15)), NOW + 1000);
    expect(f.holds(VDM, NOW + 1000)).toBe(false);
    expect(f.holds(VDM, NOW + STALE_AFTER + 1)).toBe(true);
  });

  it("takes a GPS past its week rollover for current", () => {
    for (const rollovers of [1, 2]) {
      const f = new ReplayFilter();
      f.hear(rmc(NOW - rollovers * ROLLOVER), NOW);
      expect(f.holds(VDM, NOW)).toBe(false);
      // in seconds, as TAG times are usually written: two rollovers back is too small a number to read as ms
      const tag = (time: number) => withTag(`c:${Math.floor(time / 1000)}`, VDM);
      expect(f.holds(tag(NOW - rollovers * ROLLOVER), NOW)).toBe(false);
      expect(f.holdsFix(new Date(NOW - rollovers * ROLLOVER).toISOString(), NOW)).toBe(false);
      expect(f.holds(tag(NOW - rollovers * ROLLOVER - STALE_AFTER - 1000), NOW)).toBe(true);
    }
  });

  it("judges the sentences of one message together", () => {
    const f = new ReplayFilter();
    expect(f.holds(tagged(PART1, NOW - 60 * MIN), NOW)).toBe(true);
    expect(f.holds(PART2, NOW)).toBe(true);
    expect(f.holds(tagged(PART1, NOW + 5000), NOW + 5000)).toBe(false);
    expect(f.holds(PART2, NOW + 5000)).toBe(false);
  });

  it("holds every sentence under the id of an old message that may still be open", () => {
    const old = (s: string) => tagged(s, NOW - 60 * MIN);
    for (const live of [(s: string) => s, (s: string) => tagged(s, NOW)]) {
      const f = new ReplayFilter();
      expect(f.holds(live(PART1), NOW)).toBe(false);
      expect(f.holds(old(PART1), NOW)).toBe(true);
      for (const s of [live(PART2), PART2, live(PART1), PART2, live(PART2)]) expect(f.holds(s, NOW + 4999)).toBe(true);
      expect(f.holds(live(VDM), NOW + 4999)).toBe(false); // a message of one sentence has no id to share
      for (const s of [live(PART1), PART2]) expect(f.holds(s, NOW + 5000)).toBe(false);
    }
  });

  it("does not hold live messages that share a sequence id", () => {
    const f = new ReplayFilter();
    for (const s of [PART1, PART1, PART2, PART2]) expect(f.holds(s, NOW)).toBe(false);
  });

  it("remembers an old GPS date over a restart, and asks a current GPS to report again", () => {
    const f = new ReplayFilter();
    f.hear(rmc(NOW), NOW);
    f.restart();
    expect(f.holds(VDM, NOW)).toBe(false);
    f.hear(rmc(Date.UTC(2014, 7, 15)), NOW + 1000);
    expect(f.holds(VDM, NOW + 1000)).toBe(true);
    f.restart();
    expect(f.holds(VDM, NOW + 2000)).toBe(true);
    f.hear(rmc(NOW + 3000), NOW + 3000);
    expect(f.holds(VDM, NOW + 3000)).toBe(false);
  });

  it("holds an NMEA 2000 message stamped with an old time", () => {
    const f = new ReplayFilter();
    expect(f.holdsFrame("2014-08-15T19:00:00.123Z", NOW)).toBe(true); // the server's bundled recording
    expect(f.holdsFrame(new Date(NOW - MIN).toISOString(), NOW)).toBe(false);
    expect(f.holdsFrame(new Date(NOW - ROLLOVER).toISOString(), NOW)).toBe(true); // a frame stamp is no GPS date
    expect(f.holdsFrame("2014-08-15-19:00:00.123", NOW)).toBe(true);
    expect(f.holdsFrame("2026-12-29-11:00:00.000", NOW)).toBe(true); // no zone: UTC, as canboat writes it
    expect(f.holdsFrame("2026-12-29-15:59:00.000", NOW)).toBe(false);
    expect(f.holdsFrame(undefined, NOW)).toBe(false);
    expect(f.holdsFrame("A173321.107", NOW)).toBe(false);
  });

  it("holds an old position, and a time-of-day one beside an old GPS date", () => {
    const f = new ReplayFilter();
    expect(f.holdsFix(undefined, NOW)).toBe(false);
    expect(f.holdsFix(new Date(NOW).toISOString(), NOW)).toBe(false);
    expect(f.holdsFix("2014-08-15T19:00:00.000Z", NOW)).toBe(true);
    expect(f.holdsFix(new Date("2014-08-15T19:00:00.000Z"), NOW)).toBe(true); // as a played log delivers it
    expect(f.holdsFix(new Date(NOW), NOW)).toBe(false);
    f.hear(rmc(Date.UTC(2014, 7, 15)), NOW);
    expect(f.holdsFix(new Date(NOW).toISOString(), NOW)).toBe(true);
  });

  it("recognises a server playing its sample data or a log", () => {
    const app = (id: string, enabled = true) =>
      Object.assign(fakeApp(), { config: { settings: { pipedProviders: [{ id, enabled }] } } });
    expect(playingRecording(app("n2k-sample-data"))).toBe(true);
    expect(playingRecording(app("nmea0183-sample-data"))).toBe(true);
    expect(playingRecording(app("n2k-sample-data", false))).toBe(false);
    expect(playingRecording(app("gps"))).toBe(false);
    expect(playingRecording(fakeApp())).toBe(false);
    const file = (dataType: string) =>
      Object.assign(fakeApp(), {
        config: {
          settings: {
            pipedProviders: [
              { id: "play", enabled: true, pipeElements: [{ type: "providers/simple", options: { type: "FileStream", subOptions: { dataType } } }] },
            ],
          },
        },
      });
    expect(playingRecording(file("Multiplexed"))).toBe(true);
    expect(playingRecording(file("NMEA0183"))).toBe(false);
    // signalk-server's settings/multiplexed.json
    const shipped = [{ type: "providers/filestream" }, { type: "providers/liner" }, { type: "providers/multiplexedlog" }];
    const config = { settings: { pipedProviders: [{ id: "multiplexedFromFile", pipeElements: shipped }] } };
    expect(playingRecording(Object.assign(fakeApp(), { config }))).toBe(true);
    expect(playingRecording(Object.assign(fakeApp(), { argv: { data: "boat.log" } }))).toBe(true);
    expect(playingRecording(Object.assign(fakeApp(), { argv: {} }))).toBe(false);
  });
});

describe("self-reported position", () => {
  it("is not built from an old GPS position, name included, and resumes with a current one", () => {
    const value = { latitude: 59.9, longitude: 23.4 };
    const app = fakeApp({ name: "AAVA", "navigation.position": { value, timestamp: "2014-08-15T19:00:00.000Z" } });
    const out: string[] = [];
    const own = new OwnShip(app, (s) => out.push(s));
    own.tick(NOW);
    expect(out).toEqual([]);
    app.self["navigation.position"] = { value, timestamp: new Date(NOW + MIN).toISOString() };
    own.tick(NOW + MIN);
    expect(out).toHaveLength(2); // position and name
  });
});
