import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import {
  isTokenStation,
  vesselActivity,
  bearing,
  distanceNM,
  formatDistance,
  shortAge,
  isValidImo,
  isVolunteer,
  stationName,
  stationStatus,
  stationDescription,
  vesselDescription,
  vesselTitle,
  stationTitle,
  volunteerReceiver,
  stationTitles,
  stationMatches,
  uptimePercent,
  fitBox,
  creditLine,
  vesselMix,
  indexAt,
  interpolateAt,
  mergeTrack,
  parseDestination,
  parseEta,
  parsePlace,
  parseVesselParam,
  submitTarget,
  queriedEni,
  adoptedKind,
  derivedKind,
  mmsiSegment,
  shipClass,
  silences,
  speedAt,
  splitTrack,
  TRACK_GAP_MS,
  trackGap,
  vesselPath,
  vesselDimensions,
  viewBoxes,
  centerBoxes,
  vesselSlug,
} from "./ais";

describe("vesselSlug", () => {
  it("lowercases and hyphenates", () => {
    expect(vesselSlug("GLOVIS CAPTAIN")).toBe("glovis-captain");
  });

  it("strips diacritics rather than dropping the letters", () => {
    expect(vesselSlug("CÔTE D'IVOIRE")).toBe("cote-d-ivoire");
    expect(vesselSlug("MÅLØY")).toBe("maloy");
  });

  // NFD leaves these alone because they are letters, not accented bases, so without
  // transliteration they vanish and the slug becomes unreadable.
  it("transliterates Nordic letters instead of dropping them", () => {
    expect(vesselSlug("Ærø Færgen")).toBe("aero-faergen");
    expect(vesselSlug("BJØRN")).toBe("bjorn");
    expect(vesselSlug("Þór")).toBe("thor");
  });

  it("collapses runs and trims edges, so no slug ends in a hyphen", () => {
    expect(vesselSlug("  M/V  ***SEA*** BREEZE  ")).toBe("m-v-sea-breeze");
  });

  it("is empty for a nameless or unusable name, which yields a bare MMSI URL", () => {
    expect(vesselSlug(undefined)).toBe("");
    expect(vesselSlug("")).toBe("");
    expect(vesselSlug("***")).toBe("");
  });

  // The server builds vessel page URLs for IndexNow with its own port of this function (server/slug.go),
  // held to the same answers by the same fixture.
  it("answers as the server's port does", () => {
    const cases: Array<{ name: string; slug: string }> = JSON.parse(readFileSync(new URL("../../../server/testdata/vessel-slugs.json", import.meta.url), "utf8"));
    expect(cases.length).toBeGreaterThan(20);
    for (const { name, slug } of cases) expect(vesselSlug(name), name).toBe(slug);
  });

  it("caps length without leaving a trailing hyphen", () => {
    const slug = vesselSlug("A".repeat(40) + " " + "B".repeat(40));
    expect(slug.length).toBeLessThanOrEqual(60);
    expect(slug.endsWith("-")).toBe(false);
  });
});

describe("vesselPath", () => {
  it("appends the slug when the vessel has a name", () => {
    expect(vesselPath(440468000, "GLOVIS CAPTAIN")).toBe("/vessels/440468000-glovis-captain");
  });

  it("omits the separator entirely when there is no name", () => {
    expect(vesselPath(440468000)).toBe("/vessels/440468000");
    expect(vesselPath(440468000, "***")).toBe("/vessels/440468000");
  });

  it("leaves gear's name out, which is a serial and a battery level", () => {
    expect(vesselPath(994168892, "994168892-75%", "gear")).toBe("/vessels/994168892");
    expect(vesselPath(992576072, "AQUACULTURE 1", "aton")).toBe("/vessels/992576072-aquaculture-1");
  });
});

describe("mmsiSegment", () => {
  it("writes nine digits, so a coast station is not read as an IMO number", () => {
    expect(mmsiSegment(2573104)).toBe("002573104");
    expect(mmsiSegment(440468000)).toBe("440468000");
  });
});

describe("parseVesselParam", () => {
  it("reads a bare MMSI", () => {
    expect(parseVesselParam("440468000")).toEqual({ mmsi: 440468000, slug: "" });
  });

  it("reads an MMSI with a slug", () => {
    expect(parseVesselParam("440468000-glovis-captain")).toEqual({
      mmsi: 440468000,
      slug: "glovis-captain",
    });
  });

  it("keeps a wrong slug so the route can redirect to the canonical one", () => {
    expect(parseVesselParam("440468000-old-name")?.slug).toBe("old-name");
  });

  it("rejects anything that is not an MMSI", () => {
    expect(parseVesselParam("")).toBeUndefined();
    expect(parseVesselParam("abc")).toBeUndefined();
    expect(parseVesselParam("-glovis")).toBeUndefined();
    expect(parseVesselParam("1234567890")).toBeUndefined();
    expect(parseVesselParam("0")).toBeUndefined();
  });

  // The pair has to round-trip, or every vessel URL redirects forever.
  it("round-trips with vesselPath", () => {
    for (const name of ["GLOVIS CAPTAIN", "Ærø Færgen", undefined, "***"]) {
      const path = vesselPath(440468000, name);
      const parsed = parseVesselParam(path.replace("/vessels/", ""));
      expect(parsed?.mmsi).toBe(440468000);
      expect(parsed?.slug).toBe(vesselSlug(name));
    }
  });
});

describe("derivedKind", () => {
  it("decides as the server does, on the cases both are tested against", () => {
    const fixture = JSON.parse(readFileSync(new URL("../../../server/testdata/derived_kinds.json", import.meta.url), "utf8")) as {
      cases: Array<{ mmsi: number; name: string; shipType: number; length: number; beam: number; navStatus: number; want: string }>;
    };
    expect(fixture.cases.length).toBeGreaterThan(0);
    for (const c of fixture.cases) {
      expect(derivedKind(c.mmsi, c), `${c.mmsi} ${c.name}`).toBe(c.want);
    }
  });
});

describe("adoptedKind", () => {
  it("lets a ship type the stream missed make its gear a vessel", () => {
    // Part A of message 24 heard, part B not; the tile knows type 37.
    expect(adoptedKind(368472570, { kind: "gear", name: "BUOY TIME", shipType: 37 }, "vessel")).toBe("vessel");
  });

  it("keeps the server's gear for a hull the stream has not heard", () => {
    expect(adoptedKind(260400999, { kind: "vessel" }, "gear")).toBe("gear");
  });

  it("takes an aid the server knows, and keeps what a message set", () => {
    expect(adoptedKind(992576072, { kind: "gear", name: "AQUACULTURE BUOY 1" }, "aton")).toBe("aton");
    expect(adoptedKind(992576072, { kind: "aton", name: "AQUACULTURE BUOY 1" }, "gear")).toBe("aton");
  });

  it("decides gear the stream can tell by name", () => {
    expect(adoptedKind(254301782, { kind: "vessel", name: "HSD-NET-84%" }, "vessel")).toBe("gear");
  });
});

describe("shipClass", () => {
  it("prefers the AIS kind over the ship type", () => {
    expect(shipClass("aton", 70)).toBe("aton");
    expect(shipClass("base", undefined)).toBe("base");
    expect(shipClass("sar", 0)).toBe("sar");
    expect(shipClass("gear", 30)).toBe("gear");
  });

  it("maps ITU type ranges", () => {
    expect(shipClass("vessel", 30)).toBe("fishing");
    expect(shipClass("vessel", 36)).toBe("pleasure");
    expect(shipClass("vessel", 52)).toBe("special");
    expect(shipClass("vessel", 60)).toBe("passenger");
    expect(shipClass("vessel", 70)).toBe("cargo");
    expect(shipClass("vessel", 89)).toBe("tanker");
  });

  it("falls back to other for unknown or absent types", () => {
    expect(shipClass("vessel", undefined)).toBe("other");
    expect(shipClass("vessel", 0)).toBe("other");
    expect(shipClass("vessel", 99)).toBe("other");
  });
});

describe("parseEta", () => {
  const now = new Date("2026-09-21T12:00:00Z");

  it("reads the transmitted form", () => {
    expect(parseEta("09-25 16:00", now)?.toISOString()).toBe("2026-09-25T16:00:00.000Z");
  });

  it("defaults a missing time to midnight", () => {
    expect(parseEta("09-25", now)?.toISOString()).toBe("2026-09-25T00:00:00.000Z");
  });

  // The whole reason the year is inferred rather than assumed to be the current one.
  it("rolls into next year when that is nearer", () => {
    const newYear = new Date("2026-12-28T12:00:00Z");
    expect(parseEta("01-03 08:00", newYear)?.toISOString()).toBe("2027-01-03T08:00:00.000Z");
  });

  it("rolls back a year when that is nearer", () => {
    const january = new Date("2026-01-03T12:00:00Z");
    expect(parseEta("12-28 08:00", january)?.toISOString()).toBe("2025-12-28T08:00:00.000Z");
  });

  it("rejects the sentinel and impossible dates senders transmit", () => {
    for (const bad of ["00-00 24:60", "", undefined, "13-01 00:00", "02-30 00:00", "garbage"]) {
      expect(parseEta(bad, now)).toBeUndefined();
    }
  });
});

describe("parsePlace", () => {
  it("decodes the country half of a UN/LOCODE", () => {
    expect(parsePlace("USCHS")).toMatchObject({ country: "United States", code: "CHS" });
    expect(parsePlace("NL RTM")).toMatchObject({ country: "Netherlands", code: "RTM" });
  });

  // US inland towing units emit a country and a facility code joined by a caret.
  it("decodes the country half of a caret facility code", () => {
    expect(parsePlace("US^0XG5")).toMatchObject({ country: "United States", code: "0XG5" });
    expect(parsePlace("US^0NP9")).toMatchObject({ code: "0NP9" });
  });

  it("keeps free text as sent", () => {
    expect(parsePlace("FOURCHON")).toEqual({ raw: "FOURCHON" });
    expect(parsePlace("CH 16")).toEqual({ raw: "CH 16" });
  });

  it("treats a placeholder as nothing reported", () => {
    for (const p of ["XX XXX", "?? ???", "-", "  ", "", undefined, "...."]) {
      expect(parsePlace(p)).toBeUndefined();
    }
  });
});

describe("parseDestination", () => {
  it("splits an origin and a destination on the separator", () => {
    expect(parseDestination("USSAV>USORF")).toEqual({
      from: { raw: "USSAV", flag: "🇺🇸", country: "United States", code: "SAV" },
      to: { raw: "USORF", flag: "🇺🇸", country: "United States", code: "ORF" },
    });
  });

  it("tolerates spaces around the separator", () => {
    const v = parseDestination("US ORF > MY PKG");
    expect(v?.from).toMatchObject({ code: "ORF", country: "United States" });
    expect(v?.to).toMatchObject({ code: "PKG", country: "Malaysia" });
  });

  it("drops a placeholder half and keeps the real one", () => {
    expect(parseDestination("XX XXX>US^0G7C")?.from).toBeUndefined();
    expect(parseDestination("XX XXX>US^0G7C")?.to).toMatchObject({ code: "0G7C" });
    expect(parseDestination("US^0GR0>?? ???")?.to).toBeUndefined();
    expect(parseDestination("US^0GR0>?? ???")?.from).toMatchObject({ code: "0GR0" });
  });

  it("is nothing when both halves are placeholders", () => {
    expect(parseDestination("XX XXX>?? ???")).toBeUndefined();
    expect(parseDestination("")).toBeUndefined();
  });

  it("reads a lone destination with no separator", () => {
    expect(parseDestination("NANTUCKET ROUTE")).toEqual({ to: { raw: "NANTUCKET ROUTE" } });
    expect(parseDestination("USNYC")?.to).toMatchObject({ code: "NYC" });
  });
});

describe("mergeTrack", () => {
  const history: Array<[number, number]> = [
    [-76.1, 37.1],
    [-76.2, 37.0],
  ];
  const end = Date.parse("2026-09-28T18:00:00Z");

  it("drops live positions the history already covers", () => {
    const live: Array<[number, number, number]> = [
      [-76.15, 37.05, end - 600_000],
      [-76.18, 37.02, end - 60_000],
    ];
    expect(mergeTrack(history, end, live)).toEqual(history);
  });

  it("extends the history with newer positions only", () => {
    const live: Array<[number, number, number]> = [
      [-76.15, 37.05, end - 60_000],
      [-76.3, 36.9, end + 60_000],
    ];
    expect(mergeTrack(history, end, live)).toEqual([...history, [-76.3, 36.9]]);
  });

  it("uses every live position when there is no history", () => {
    const live: Array<[number, number, number]> = [[-76.15, 37.05, 1]];
    expect(mergeTrack([], 0, live)).toEqual([[-76.15, 37.05]]);
  });

  it("never reorders the history it was given", () => {
    expect(mergeTrack(history, end, [])).toEqual(history);
  });
});

describe("splitTrack", () => {
  const coords: Array<[number, number]> = [
    [0, 0],
    [1, 1],
    [2, 2],
    [3, 3],
  ];
  const minute = 60_000;

  it("keeps a continuous track whole", () => {
    const times = [0, minute, 2 * minute, 3 * minute];
    expect(splitTrack(coords, silences(times))).toEqual([coords]);
  });

  // The case that drew a 208 km line across 14 hours of silence.
  it("breaks where the vessel went unheard", () => {
    const times = [0, minute, 14 * 60 * minute, 14 * 60 * minute + minute];
    expect(splitTrack(coords, silences(times))).toEqual([
      [
        [0, 0],
        [1, 1],
      ],
      [
        [2, 2],
        [3, 3],
      ],
    ]);
  });

  it("drops a segment that is a single point, since a line needs two", () => {
    const times = [0, 31 * minute, 62 * minute, 62 * minute + minute];
    expect(splitTrack(coords, silences(times))).toEqual([
      [
        [2, 2],
        [3, 3],
      ],
    ]);
  });

  it("is empty for nothing to draw", () => {
    expect(splitTrack([], silences([]))).toEqual([]);
    expect(splitTrack([[0, 0]], silences([0]))).toEqual([]);
  });
});

describe("indexAt", () => {
  const times = [10, 20, 30, 40];

  it("finds the last position at or before the time", () => {
    expect(indexAt(times, 10)).toBe(0);
    expect(indexAt(times, 25)).toBe(1);
    expect(indexAt(times, 40)).toBe(3);
    expect(indexAt(times, 99)).toBe(3);
  });

  // Scrubbing into a gap should hold the last known position, not jump ahead.
  it("is -1 before the track starts", () => {
    expect(indexAt(times, 9)).toBe(-1);
    expect(indexAt([], 5)).toBe(-1);
  });
});

describe("interpolateAt", () => {
  const coords: Array<[number, number]> = [
    [0, 0],
    [10, 10],
  ];

  it("interpolates between two reports", () => {
    const r = interpolateAt(coords, [0, 100], 50);
    expect(r?.point).toEqual([5, 5]);
    expect(r?.inGap).toBe(false);
  });

  // Inside a gap the position is a guess, and the caller has to show it as one.
  it("marks a position inside a gap", () => {
    const hour = 3_600_000;
    const r = interpolateAt(coords, [0, 14 * hour], 7 * hour);
    expect(r?.point).toEqual([5, 5]);
    expect(r?.inGap).toBe(true);
  });

  it("clamps to the ends", () => {
    expect(interpolateAt(coords, [10, 20], 5)?.point).toEqual([0, 0]);
    expect(interpolateAt(coords, [10, 20], 99)?.point).toEqual([10, 10]);
    expect(interpolateAt([], [], 1)).toBeUndefined();
  });
});

describe("distanceNM", () => {
  it("measures a minute of latitude as a mile, and across the antimeridian", () => {
    expect(distanceNM([0, 0], [1 / 60, 0])).toBeCloseTo(1, 2);
    expect(distanceNM([-17, 179.9], [-17, -179.9])).toBeLessThan(12);
  });
});

describe("formatDistance", () => {
  it("keeps a decimal close by and groups thousands far off", () => {
    expect(formatDistance(0.43)).toBe("0.4 nm");
    expect(formatDistance(37.4)).toBe("37 nm");
    expect(formatDistance(8412)).toBe("8,412 nm");
  });
});

describe("shortAge", () => {
  it("counts hours for two days, then days", () => {
    expect(shortAge(45)).toBe("45s");
    expect(shortAge(600)).toBe("10m");
    expect(shortAge(47 * 3600)).toBe("47h");
    expect(shortAge(935 * 3600)).toBe("39d");
  });
});

describe("bearing", () => {
  it("reads the cardinal directions", () => {
    expect(Math.round(bearing([0, 0], [0, 1]))).toBe(0);
    expect(Math.round(bearing([0, 0], [1, 0]))).toBe(90);
    expect(Math.round(bearing([0, 0], [0, -1]))).toBe(180);
    expect(Math.round(bearing([0, 0], [-1, 0]))).toBe(270);
  });

  it("stays within a single turn", () => {
    for (const to of [[1, 1], [-1, -1], [179, 10], [-179, -10]] as Array<[number, number]>) {
      const b = bearing([0, 0], to);
      expect(b).toBeGreaterThanOrEqual(0);
      expect(b).toBeLessThan(360);
    }
  });
});

describe("isValidImo", () => {
  it("accepts numbers whose seventh digit is the weighted check", () => {
    expect(isValidImo(9551973)).toBe(true); // Happy Dynamic
    expect(isValidImo(9074729)).toBe(true);
  });

  it("rejects a wrong check digit and a transposition that breaks it", () => {
    expect(isValidImo(9551974)).toBe(false);
    expect(isValidImo(9559173)).toBe(false);
  });

  it("rejects anything that is not seven digits", () => {
    expect(isValidImo(undefined)).toBe(false);
    expect(isValidImo(0)).toBe(false);
    expect(isValidImo(955197)).toBe(false);
    expect(isValidImo(95519730)).toBe(false);
  });
});

describe("vesselDimensions", () => {
  const at = (toBow: number, toStern: number, toPort: number, toStarboard: number) => ({ toBow, toStern, toPort, toStarboard });

  it("draws the hull and antenna from full offsets", () => {
    expect(vesselDimensions(at(150, 50, 12, 20))).toEqual({ length: 200, beam: 32, antenna: at(150, 50, 12, 20) });
  });
  it("draws no antenna when A and C are zero, the reference point being unavailable", () => {
    expect(vesselDimensions(at(0, 200, 0, 32))).toEqual({ length: 200, beam: 32, antenna: undefined });
    expect(vesselDimensions(at(0, 200, 12, 20))).toEqual({ length: 200, beam: 32, antenna: undefined });
  });
  it("falls back to length and beam when a pair of offsets is absent", () => {
    expect(vesselDimensions(at(150, 50, 0, 0), 200, undefined)).toBeUndefined();
    expect(vesselDimensions(at(0, 0, 12, 20), 200, 32)).toEqual({ length: 200, beam: 32 });
  });
  it("falls back to length and beam without offsets", () => {
    expect(vesselDimensions(undefined, 90, 14)).toEqual({ length: 90, beam: 14 });
    expect(vesselDimensions(at(0, 0, 0, 0), 90, 14)).toEqual({ length: 90, beam: 14 });
  });
  it("draws nothing for all zeros, saturated fields, or absurd sizes", () => {
    expect(vesselDimensions(at(0, 0, 0, 0))).toBeUndefined();
    expect(vesselDimensions(at(511, 20, 10, 10), 531, 20)).toBeUndefined();
    expect(vesselDimensions(at(100, 20, 63, 10))).toBeUndefined();
    expect(vesselDimensions(undefined, 1, 1)).toBeUndefined();
    expect(vesselDimensions(undefined, 90, 0)).toBeUndefined();
  });
});

describe("speedAt", () => {
  const min = 60_000;
  // Reports at 0 and 10 minutes, then silence for an hour, then one at 70 minutes.
  const track = { times: [0, 10 * min, 70 * min], sog: [4, 8, 12] };

  it("interpolates between close reports and keeps each report's own speed", () => {
    expect(speedAt(track, 0)).toBe(4);
    expect(speedAt(track, 5 * min)).toBe(6);
    expect(speedAt(track, 10 * min)).toBe(8);
    expect(speedAt(track, 70 * min)).toBe(12);
  });
  it("has no speed inside a gap, or long after the last report", () => {
    expect(speedAt(track, 11 * min)).toBeUndefined();
    expect(speedAt(track, 69 * min)).toBeUndefined();
    expect(speedAt(track, 80 * min)).toBe(12);
    expect(speedAt(track, 101 * min)).toBeUndefined();
    expect(speedAt(track, -1)).toBeUndefined();
  });
});

describe("centerBoxes", () => {
  const area = (boxes: Array<[number, number, number, number]>) => boxes.reduce((sum, [s, w, n, e]) => sum + (n - s) * (e - w), 0);
  it("stays within the cap, around the point", () => {
    const boxes = centerBoxes([35.23, -80.84], 100);
    expect(boxes).toHaveLength(1);
    expect(area(boxes)).toBeLessThanOrEqual(100);
    const [s, w, n, e] = boxes[0]!;
    expect((s + n) / 2).toBeCloseTo(35.23, 5);
    expect((w + e) / 2).toBeCloseTo(-80.84, 5);
    // Square on the ground: wider in longitude by 1/cos(lat).
    expect((e - w) * Math.cos((35.23 * Math.PI) / 180)).toBeCloseTo(n - s, 5);
  });
  it("splits at the antimeridian", () => {
    const boxes = centerBoxes([-17, 179], 100);
    expect(boxes).toHaveLength(2);
    expect(area(boxes)).toBeLessThanOrEqual(100);
  });
});

describe("viewBoxes", () => {
  it("keeps a view inside the world as one box", () => {
    expect(viewBoxes(50, 2, 60, 12)).toEqual([[50, 2, 60, 12]]);
  });
  it("splits a view across the antimeridian into a box either side", () => {
    expect(viewBoxes(-20, 170, -10, 188)).toEqual([
      [-20, 170, -10, 180],
      [-20, -180, -10, -172],
    ]);
    expect(viewBoxes(-20, -190, -10, -170)).toEqual([
      [-20, 170, -10, 180],
      [-20, -180, -10, -170],
    ]);
  });
  it("takes a view wider than the world, or a wrapped copy of it, as the world or its place in it", () => {
    expect(viewBoxes(-80, -300, 80, 300)).toEqual([[-80, -180, 80, 180]]);
    expect(viewBoxes(50, 362, 60, 372)).toEqual([[50, 2, 60, 12]]);
  });
});

describe("isVolunteer", () => {
  it("counts the kinds people run", () => {
    for (const s of ["udp:24dfc99708ff", "station:ed25519:abc", "http:ed25519:abc", "v1:abc", "mmsi:367430440", "peer:mldsa44:N"]) {
      expect(isVolunteer(s)).toBe(true);
    }
  });
  it("leaves out feeds and aggregates", () => {
    for (const s of ["aishub", "aisstream", "kystverket", "barentswatch", "digitraffic"]) expect(isVolunteer(s)).toBe(false);
    expect(isVolunteer(undefined)).toBe(false);
  });
});

describe("stationMatches", () => {
  const st = { station: "station:ed25519:mFbn0k5uAk_PRO8CpX7H", name: "Pier", near: "Tromsø, Norway" };

  it("finds a station by name or nearest place, ignoring case and accents", () => {
    expect(stationMatches(st, "pIER")).toBe(true);
    expect(stationMatches(st, " tromso ")).toBe(true);
    expect(stationMatches({ station: "udp:1", near: "Ålesund, Norway" }, "near alesund")).toBe(true);
    expect(stationMatches({ station: "digitraffic" }, "finland")).toBe(true);
  });

  it("finds a station by part of its id only with the id's own case", () => {
    expect(stationMatches(st, "pX7H")).toBe(true);
    expect(stationMatches(st, "PX7H")).toBe(false);
  });

  it("matches the end of an id an anonymous title shows in the id's own case", () => {
    const anonymous = { station: "station:ed25519:mFbn0k5uAk_PRO8CpX7H" };
    expect(stationMatches(anonymous, "anonymous")).toBe(true);
    expect(stationMatches(anonymous, "pX7H")).toBe(true);
    expect(stationMatches(anonymous, "px7h")).toBe(false);
  });

  it("finds nothing for an empty search", () => {
    expect(stationMatches(st, "  ")).toBe(false);
  });
});

describe("stationTitles", () => {
  it("prefers the name, then the place, then the feed, then the end of the id", () => {
    expect(stationTitle({ station: "udp:1", name: "Pier", near: "Falmouth, MA" })).toBe("Pier");
    expect(stationTitle({ station: "udp:1", near: "Falmouth, MA" })).toBe("Near Falmouth, MA");
    expect(stationTitle({ station: "barentswatch/terra" })).toBe("BarentsWatch coastal");
    expect(stationTitle({ station: "udp:ec7cca876017" })).toBe("Anonymous …6017");
    expect(stationTitle({ station: "station:ed25519:mFbn0k5uAk_PRO8CpX7H/n2k" })).toBe("Anonymous …pX7H");
    expect(stationTitle({ station: "somefeed" })).toBe("somefeed");
    expect(stationTitle({ station: "somefeed/station:foo" })).toBe("somefeed/station:foo");
    // A node's receiver and its relayed UDP sender at the hub, and the hub's station as a node files it.
    expect(stationTitle({ station: "station:mldsa44:N/station:ed25519:mFbn0k5uAk_PRO8CpX7H" })).toBe("Anonymous …pX7H");
    expect(stationTitle({ station: "peer:mldsa44:N/udp:ec7cca876017" })).toBe("Anonymous …6017");
    expect(stationTitle({ station: "peer:mldsa44:Nabc" })).toBe("Anonymous …Nabc");
    expect(stationTitle({ station: "peer:openwaters/station:mldsa44:N/station:ed25519:mFbn0k5uAk_PRO8CpX7H" })).toBe("Anonymous …pX7H");
    expect(stationName({ station: "udp:ec7cca876017" })).toEqual({ title: "Anonymous", suffix: "…6017" });
  });
  it("tells apart stations that would read the same", () => {
    const titles = stationTitles([
      { station: "udp:aaaac34f", near: "Santa Monica, CA" },
      { station: "udp:bbbb9d1e", near: "Santa Monica, CA" },
      { station: "station:ed25519:xyz", name: "CERULEAN" },
      { station: "station:ed25519:xyz/n2k", name: "CERULEAN" },
      { station: "aishub" },
    ]);
    expect([...titles.values()]).toEqual([
      { title: "Near Santa Monica, CA", suffix: "…c34f" },
      { title: "Near Santa Monica, CA", suffix: "…9d1e" },
      { title: "CERULEAN", suffix: "…:xyz" },
      { title: "CERULEAN", suffix: "n2k" },
      { title: "AISHub" },
    ]);
  });
  it("tells a receiver heard through a node by the node", () => {
    const titles = stationTitles([
      { station: "station:ed25519:abcd" },
      { station: "station:mldsa44:N1/station:ed25519:abcd" },
      { station: "station:mldsa44:N2/station:ed25519:abcd" },
      { station: "peer:mldsa44:N3/udp:9abcd" },
    ]);
    expect([...titles.values()]).toEqual([
      { title: "Anonymous", suffix: "…abcd" },
      { title: "Anonymous", suffix: "…abcd via …4:N1" },
      { title: "Anonymous", suffix: "…abcd via …4:N2" },
      { title: "Anonymous", suffix: "…abcd via …4:N3" },
    ]);
  });
  it("tells apart labelled receivers one node relays, and one receiver a hub relays through two nodes", () => {
    const titles = stationTitles([
      { station: "peer:mldsa44:N/udp:aaaa1111", near: "Oslo" },
      { station: "peer:mldsa44:N/udp:bbbb2222", near: "Oslo" },
      { station: "peer:openwaters/station:mldsa44:N1/station:ed25519:abcd" },
      { station: "peer:openwaters/station:mldsa44:N2/station:ed25519:abcd" },
      { station: "peer:openwaters/station:ed25519:abcd" },
    ]);
    expect([...titles.values()]).toEqual([
      { title: "Near Oslo", suffix: "…1111 via …44:N" },
      { title: "Near Oslo", suffix: "…2222 via …44:N" },
      { title: "Anonymous", suffix: "…abcd via …4:N1" },
      { title: "Anonymous", suffix: "…abcd via …4:N2" },
      { title: "Anonymous", suffix: "…abcd via openwaters" },
    ]);
  });
  it("gives rows that still read the same their whole id", () => {
    const titles = stationTitles([
      { station: "station:mldsa44:Nabc" },
      { station: "peer:mldsa44:Nabc" },
      { station: "udp:5555" },
    ]);
    expect([...titles.values()]).toEqual([
      { title: "Anonymous", suffix: "station:mldsa44:Nabc" },
      { title: "Anonymous", suffix: "peer:mldsa44:Nabc" },
      { title: "Anonymous", suffix: "…5555" },
    ]);
  });
});

describe("stationStatus", () => {
  it("is live for five minutes, quiet for the hour, then offline", () => {
    expect(stationStatus(0)).toBe("live");
    expect(stationStatus(299)).toBe("live");
    expect(stationStatus(300)).toBe("quiet");
    expect(stationStatus(3599)).toBe("quiet");
    expect(stationStatus(3600)).toBe("offline");
  });
});

describe("volunteerReceiver", () => {
  it("names the receiver behind a volunteer's TAG path", () => {
    expect(volunteerReceiver("station:mmsi:368168720/n2k")).toBe("station:mmsi:368168720");
    expect(volunteerReceiver("udp:24dfc99708ff/self")).toBe("udp:24dfc99708ff");
  });
  it("leaves feed stations and plain ids alone", () => {
    expect(volunteerReceiver("barentswatch/terra")).toBeUndefined();
    expect(volunteerReceiver("station:mmsi:368168720")).toBeUndefined();
    expect(volunteerReceiver("station:mldsa44:N/station:ed25519:x")).toBeUndefined();
  });
  it("keeps a station relayed by a peer whole", () => {
    expect(volunteerReceiver("peer:mldsa44:N/udp:ab12")).toBeUndefined();
    expect(volunteerReceiver("peer:mldsa44:N/mmsi:368168720")).toBeUndefined();
    expect(volunteerReceiver("peer:openwaters/station:mldsa44:N/station:ed25519:x")).toBeUndefined();
  });
});

describe("trackGap", () => {
  it("lets a thinned track's spacing pass and still breaks at a real silence", () => {
    const hour = 3600e3;
    const times = [0, 1.9 * hour, 3.5 * hour, 9 * hour];
    const coords: Array<[number, number]> = times.map((_, i) => [i, i]);
    expect(splitTrack(coords, silences(times, trackGap(hour)))).toEqual([coords.slice(0, 3)]);
    expect(splitTrack(coords, silences(times))).toEqual([]);
    expect(trackGap(0)).toBe(TRACK_GAP_MS);
  });
});

describe("vesselTitle", () => {
  it("identifies a verified ferry even when AIS reports only high-speed craft", () => {
    expect(vesselTitle({ mmsi: 367720690, name: "GREY LADY IV", kind: "vessel", type: 40 })).toBe(
      "GREY LADY IV ferry tracker | Open Waters AIS",
    );
  });

  it("identifies an explicitly enriched ferry without classifying every passenger ship as one", () => {
    expect(vesselTitle({ mmsi: 230000001, name: "TEST FERRY", type: 60, particulars: { ship_type: "passenger ferry" } })).toContain("ferry tracker");
    expect(vesselTitle({ mmsi: 230000001, name: "CRUISE SHIP", type: 60 })).not.toContain("ferry");
    expect(vesselTitle({ mmsi: 230000001, name: "FAST CRAFT", type: 40 })).not.toContain("ferry");
  });

  it("does not give a ferry identity to fishing gear using a ship's MMSI", () => {
    expect(vesselTitle({ mmsi: 367720690, name: "BUOY", kind: "gear", type: 40 })).not.toContain("ferry");
  });

  it("does not transfer a curated service to a different vessel name on the MMSI", () => {
    expect(vesselTitle({ mmsi: 367720690, name: "ANOTHER SHIP", kind: "vessel", type: 40 })).not.toContain("ferry");
  });

  it("recognizes registered ferry service and verified ferries with generic passenger service", () => {
    expect(vesselTitle({ mmsi: 316001251, name: "QUEEN OF COWICHAN", kind: "vessel", type: 60, particulars: { service: "FERRY" } })).toContain("ferry tracker");
    expect(vesselTitle({ mmsi: 316030627, name: "SALISH ORCA", kind: "vessel", type: 60, particulars: { service: "FERRY" } })).toContain("ferry tracker");
    expect(vesselTitle({ mmsi: 366929710, name: "COHO", kind: "vessel", type: 60, particulars: { service: "Passenger (Inspected)" } })).toContain("ferry tracker");
    expect(vesselTitle({ mmsi: 230000001, name: "PASSENGER SHIP", kind: "vessel", type: 60, particulars: { service: "Passenger (Inspected)" } })).not.toContain("ferry tracker");
  });

  it("recognizes Wikidata's roll-on/roll-off passenger ship classification", () => {
    expect(vesselTitle({ mmsi: 266343000, name: "STENA SCANDINAVICA", kind: "vessel", type: 60, particulars: { ship_type: "roll-on/roll-off passenger ship" } })).toContain("ferry tracker");
    expect(vesselTitle({ mmsi: 266343000, name: "TEST SHIP", kind: "vessel", type: 70, particulars: { ship_type: "roll-on/roll-off cargo ship" } })).not.toContain("ferry tracker");
  });

  it.each(["Ferry", " car ferry ", "high‑speed ferry", "ro-ro passenger ferry", "train ferry"])("recognizes the explicit enriched type %s", (ship_type) => {
    expect(vesselTitle({ mmsi: 230000001, name: "TEST SHIP", particulars: { ship_type } })).toContain("ferry tracker");
  });

  it.each(["former ferry", "ferry tender", "passenger ship", "high-speed craft"])("does not infer a ferry from %s", (ship_type) => {
    expect(vesselTitle({ mmsi: 230000001, name: "TEST SHIP", particulars: { ship_type } })).not.toContain("ferry tracker");
  });

  it("leads with the name and says what kind of vessel it is", () => {
    expect(vesselTitle({ mmsi: 563344600, name: "EVER EDUCE", kind: "vessel", type: 70 })).toBe(
      "EVER EDUCE, cargo ship: live AIS position | Open Waters AIS",
    );
  });

  it("falls back to the MMSI for a vessel that has not sent its name", () => {
    expect(vesselTitle({ mmsi: 563344600 })).toBe("MMSI 563344600 live AIS position | Open Waters AIS");
  });

  // Bing Webmaster Tools flags titles of 70 characters or more (December 2026).
  it("drops the site name before a long name and class reach 70 characters", () => {
    expect(vesselTitle({ mmsi: 512000072, name: "AMALTAL ENTERPRISE", kind: "vessel", type: 30 })).toBe(
      "AMALTAL ENTERPRISE, fishing vessel: live AIS position",
    );
    expect(vesselTitle({ mmsi: 257474680, name: "VB NORWEGIAN FALCON", kind: "vessel", type: 52 })).toBe(
      "VB NORWEGIAN FALCON, special craft: live AIS position",
    );
  });

  it.each([
    { name: "CHINACOASTGUARD21527", kind: "sar" },
    { name: "CHINACOASTGUARD21527", type: 30 },
    { name: "CHINACOASTGUARD21527", type: 60 },
    { name: "CHINACOASTGUARD21527", type: 37 },
    { name: "CHINACOASTGUARD21527", kind: "aton" },
    { name: "CHINACOASTGUARD21527", kind: "gear" },
    { name: "A REGISTERED NAME LONGER THAN AIS ALLOWS FOR ONE SHIP" },
    { name: "A".repeat(69) },
    { name: "A".repeat(70) },
    { name: "A".repeat(71) },
  ])("keeps every title under 70 characters: %o", (v) => {
    expect(vesselTitle({ mmsi: 413875572, ...v }).length).toBeLessThan(70);
  });

  it("keeps a name that fits whole and cuts only one past the limit", () => {
    expect(vesselTitle({ mmsi: 367123456, name: "A".repeat(69) })).toBe("A".repeat(69));
    expect(vesselTitle({ mmsi: 367123456, name: "A".repeat(70) })).toBe(`${"A".repeat(68)}…`);
  });
});

describe("vesselDescription", () => {
  const ship = { mmsi: 563344600, name: "EVER EDUCE", kind: "vessel" as const, type: 70, flag: "SG", imo: 1025289, length: 369, beam: 54 };

  it("describes the ferry's usual service without claiming a current direction or arrival", () => {
    const description = vesselDescription({ mmsi: 367720690, name: "GREY LADY IV", kind: "vessel", type: 40, destination: "NANTUCKET ROUTE" });
    expect(description).toContain("Hy-Line Cruises ferry serving Hyannis–Nantucket");
    expect(description).toContain("MMSI 367720690");
    expect(description).toContain("Live AIS position and track.");
    expect(description).not.toMatch(/Bound for|bound for|arriv|ETA/);
  });

  it("does not promote a potentially historical operator into the ferry description", () => {
    const description = vesselDescription({ ...ship, type: 60, particulars: { ship_type: "car ferry", operator: "Example Ferries" } });
    expect(description).toContain("is a ferry");
    expect(description).not.toContain("Example Ferries");
  });

  it("requires a vessel name before applying a verified operator and service", () => {
    expect(vesselDescription({ mmsi: 367720690, kind: "vessel", type: 40 })).not.toContain("Hy-Line Cruises");
  });

  it("retains the ferry's IMO and last-reported place without interpreting its AIS route", () => {
    const description = vesselDescription({ ...ship, type: 60, near: "Tsawwassen, Canada", destination: "TSA<>SWB", particulars: { service: "FERRY" } });
    expect(description).toContain("IMO 1025289");
    expect(description).toContain("Last reported near Tsawwassen, Canada.");
    expect(description).not.toContain("bound for");
  });

  it("says what the vessel is, where it was last heard, and where it is going", () => {
    expect(vesselDescription({ ...ship, near: "Sinhyeon, South Korea", destination: "SEA TRIAL(SHI-2678)" })).toBe(
      "EVER EDUCE is a 369 m cargo ship flagged in Singapore (MMSI 563344600, IMO 1025289). " +
        "Last reported near Sinhyeon, South Korea, bound for SEA TRIAL(SHI-2678). Live AIS position and track.",
    );
  });

  it("states no time, which a search result would show long after it was true", () => {
    expect(vesselDescription({ ...ship, near: "Busan, South Korea" })).not.toMatch(/\bago\b|GMT|UTC|2026/);
  });

  it("gives the length the vessel reports, not a register's, which would need its credit beside it", () => {
    expect(vesselDescription({ ...ship, particulars: { length: 340 } } as Parameters<typeof vesselDescription>[0])).toContain("a 369 m");
  });

  it("names the flag, with the article its name takes", () => {
    expect(vesselDescription({ ...ship, flag: "MH" })).toContain("cargo ship flagged in the Marshall Islands (");
    expect(vesselDescription({ ...ship, flag: "lr" })).toContain("cargo ship flagged in Liberia (");
  });

  it("leaves out what the vessel has not sent", () => {
    expect(vesselDescription({ mmsi: 244001221, name: "WABI SABI", kind: "vessel", type: 37 })).toBe(
      "WABI SABI is a pleasure craft (MMSI 244001221). Live AIS position and track.",
    );
    // A nameless vessel is labelled by its MMSI once.
    expect(vesselDescription({ mmsi: 244001221, kind: "vessel", type: 37 })).toBe("MMSI 244001221 is a pleasure craft. Live AIS position and track.");
  });

  it("reads the destination's far end and skips a placeholder", () => {
    expect(vesselDescription({ ...ship, destination: "NLRTM>SGSIN" })).toContain("Bound for SGSIN.");
    expect(vesselDescription({ ...ship, destination: "XXXXX" })).not.toContain("Bound");
  });

  it("tells a distress beacon from a search and rescue aircraft by its MMSI", () => {
    expect(vesselDescription({ mmsi: 970123456, name: "SART TEST", kind: "sar" })).toContain("is a search and rescue beacon");
    expect(vesselDescription({ mmsi: 111257005, name: "RESCUE 1", kind: "sar" })).toContain("is a search and rescue aircraft");
    expect(vesselTitle({ mmsi: 111257005, name: "RESCUE 1", kind: "sar" })).toBe("RESCUE 1, search and rescue aircraft: live AIS position");
  });

  it("takes the article the words are said with", () => {
    expect(vesselDescription({ ...ship, length: 80 })).toContain("is an 80 m");
    expect(vesselDescription({ ...ship, length: 11, flag: undefined })).toContain("is an 11 m cargo ship");
    expect(vesselDescription({ ...ship, length: 110 })).toContain("is a 110 m");
    expect(vesselDescription({ ...ship, length: undefined })).toContain("is a cargo ship flagged in");
    expect(vesselDescription({ mmsi: 992446000, name: "BUOY", kind: "aton" })).toContain("is an aid to navigation");
  });
});

describe("stationDescription", () => {
  const st = { vessels: 225, vessels_24h: 645, events: { last_24h: 873404 }, last_age_s: 2 };

  it("counts vessels over the same 24 hours as messages, as the share card does", () => {
    expect(stationDescription("Near Milazzo, Italy", st)).toMatch(
      /^AIS receiving station Near Milazzo, Italy: 645 vessels and 873,404 messages in 24 hours, last message /,
    );
  });

  it("leaves the vessels out while the station's counts are not in, as its card does", () => {
    expect(stationDescription("x", { ...st, vessels: 0, vessels_24h: 0 })).toContain(": 873,404 messages in 24 hours");
    // A station that sent nothing has 0 vessels, which is so.
    expect(stationDescription("x", { ...st, vessels: 0, vessels_24h: 0, events: { last_24h: 0 } })).toContain(": 0 vessels and 0 messages");
  });

  it("counts one vessel or message in the singular", () => {
    expect(stationDescription("x", { ...st, vessels_24h: 1, events: { last_24h: 1 } })).toContain(": 1 vessel and 1 message in 24 hours");
  });

  it("falls back to the 30-minute count from a server without the 24-hour one", () => {
    expect(stationDescription("x", { ...st, vessels_24h: undefined })).toContain(": 225 vessels and");
  });
});

describe("vesselActivity", () => {
  it("says what a vessel is doing and where", () => {
    expect(vesselActivity({ nav_status: 5, sog: 0, near: "Monaco" })).toBe("Moored near Monaco");
    expect(vesselActivity({ nav_status: 0, sog: 11.4, near: "Antibes, France" })).toBe("Under way near Antibes, France");
    expect(vesselActivity({ nav_status: 8, sog: 7 })).toBe("Sailing");
    expect(vesselActivity({ nav_status: 1, sog: 0.8 })).toBe("At anchor");
    // No status: moving reads as under way, still says only where.
    expect(vesselActivity({ sog: 12 })).toBe("Under way");
    expect(vesselActivity({ sog: 0, near: "Nassau" })).toBe("Near Nassau");
    expect(vesselActivity({})).toBeUndefined();
  });
});

describe("fitBox", () => {
  it("turns the TileJSON's west, south, east, north into the map's south, west, north, east", () => {
    expect(fitBox([15.1, 37.2, 16.4, 38.9])).toEqual([37.2, 15.1, 38.9, 16.4]);
    expect(fitBox(undefined)).toBeUndefined();
    expect(fitBox([1, 2])).toBeUndefined();
  });
});

describe("creditLine", () => {
  const own = "Open Waters AIS (https://openwaters.io/ais/)";
  const kystverket = "Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration.";
  it("says the network's own credit once and each source's as the source words it", () => {
    expect(
      creditLine(
        { station: own, aisstream: `${own}. aisstream.io`, kystverket: `${own}. ${kystverket}` },
        { kystverket: `${own}. ${kystverket}` },
      ),
    ).toBe(`${own}. aisstream.io. ${kystverket}`);
    expect(creditLine({ station: own })).toBe(own);
    expect(creditLine(undefined, {})).toBe("");
  });
});

describe("uptimePercent", () => {
  it("rounds down, so only every hour reads 100, and has none while unknown", () => {
    expect(uptimePercent(167 / 168)).toBe(99);
    expect(uptimePercent(1)).toBe(100);
    expect(uptimePercent(0.29)).toBe(29);
    expect(uptimePercent(0)).toBe(0);
    expect(uptimePercent(null)).toBeUndefined();
    expect(uptimePercent(undefined)).toBeUndefined();
  });
});

describe("vesselMix", () => {
  it("adds ship types up into the map's classes, most first and other last", () => {
    expect(vesselMix({ "70": [5, 1], "79": [2, 2], "0": [9, 0], "36": [3, 3], base: [1, 0] })).toEqual([
      { cls: "cargo", vessels: 7, only: 3 },
      { cls: "pleasure", vessels: 3, only: 3 },
      { cls: "base", vessels: 1, only: 0 },
      { cls: "other", vessels: 9, only: 0 },
    ]);
    expect(vesselMix(undefined)).toEqual([]);
  });
});

it("accepts canonical public station keys from the token page", () => {
  const prefix = "station:ed25519:" + "A".repeat(42);
  expect(isTokenStation(prefix + "A")).toBe(true);
  expect(isTokenStation(prefix + "B")).toBe(false);
  expect(isTokenStation(prefix)).toBe(false);
});

describe("submitTarget", () => {
  it("opens seven or nine digits as /vessels/{digits} and leaves everything else on the results", () => {
    expect(submitTarget("9241061")).toBe("/vessels/9241061");
    expect(submitTarget("244650946")).toBe("/vessels/244650946");
    expect(submitTarget("02103547")).toBeUndefined();
    expect(submitTarget("ENI 02103547")).toBeUndefined();
    expect(submitTarget("rhein")).toBeUndefined();
    expect(submitTarget("2446509461")).toBeUndefined();
  });
});

describe("queriedEni", () => {
  it("reads eight digits as the server does, with or without the ENI prefix", () => {
    expect(queriedEni("02103547")).toBe("02103547");
    expect(queriedEni("ENI 02103547")).toBe("02103547");
    expect(queriedEni("eni02103547")).toBe("02103547");
    expect(queriedEni("ENI   02103547")).toBe("02103547");
    expect(queriedEni(" 02103547 ")).toBe("02103547");
    expect(queriedEni("0210 3547")).toBeUndefined();
    expect(queriedEni("ENI 0210 3547")).toBeUndefined();
    expect(queriedEni("9241061")).toBeUndefined();
    expect(queriedEni("rhein")).toBeUndefined();
    expect(queriedEni("00000000")).toBeUndefined();
    expect(queriedEni("ENI\u00a002103547")).toBeUndefined();
  });
});
