import { execFileSync } from "node:child_process";
import { expect, it, vi } from "vitest";
import { fleetFiles, getFleet } from "./fleets.server";
import { cases, incidentFiles } from "./incidents.server";
import { installSnapshot, refreshContent, type Snapshot } from "./content.server";

const snapshot: Snapshot = { version: 1, edition: Number(process.env.GITHUB_RUN_NUMBER ?? 0), fleets: fleetFiles, incidents: incidentFiles };

it("publishes exactly the files validated by the client", () => {
  const encoded = execFileSync(process.execPath, ["scripts/content.mjs"], { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
  const { attribution, ...published } = JSON.parse(encoded);
  expect(published).toEqual(snapshot);
  for (const [path, raw] of Object.entries(incidentFiles)) {
    const ship = JSON.parse(raw);
    expect(attribution[path]).toContain("Open Waters AIS");
    expect(attribution[path]).toContain(ship.barentsWatch ? "NLOD" : ship.volunteer ? "CC0" : "AISHub");
  }
});

it("rejects a missing marker report without changing either catalog", () => {
  const before = getFleet("");
  const previous = cases;
  const [path, raw] = Object.entries(incidentFiles)[0]!;
  const record = JSON.parse(raw);
  record.marker.report = "missing";
  expect(() => installSnapshot({ ...snapshot, incidents: { [path]: JSON.stringify(record) } })).toThrow();
  expect(getFleet("")).toBe(before);
  expect(cases).toBe(previous);
});

it("refreshes both catalogs together and revalidates after a minute", async () => {
  const next = structuredClone(snapshot);
  next.edition++;
  const [path, raw] = Object.entries(next.incidents)[0]!;
  next.incidents[path] = JSON.stringify({ ...JSON.parse(raw), story: "New evidence" });
  next.fleets["./added.yaml"] = "title: Added\nsummary: New fleet\nvessels: [{name: Example}]";
  const request = vi.fn()
    .mockResolvedValueOnce(Response.json(next, { headers: { etag: '"v2"' } }))
    .mockResolvedValueOnce(new Response(null, { status: 304 }))
    .mockResolvedValueOnce(Response.json(snapshot));
  vi.stubGlobal("fetch", request);
  vi.useFakeTimers();
  try {
    await refreshContent();
    expect(cases.some(c => c.story === "New evidence")).toBe(true);
    expect(getFleet("added")?.title).toBe("Added");
    await refreshContent();
    expect(request).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(61_000);
    await refreshContent();
    expect(request.mock.calls[1]?.[1].headers["If-None-Match"]).toBe('"v2"');
    vi.advanceTimersByTime(61_000);
    await refreshContent();
    expect(getFleet("added")?.title).toBe("Added");
  } finally {
    installSnapshot(snapshot);
    vi.useRealTimers();
    vi.unstubAllGlobals();
  }
});

it("rejects invalid dates even when reports supply their own dates", () => {
  const record = JSON.parse(Object.values(incidentFiles)[0]!);
  record.positions = [["2026-01-01T00:00:00", 0, 0, 0], ["2026-01-01T00:01:00", 0, 0, 0]];
  record.marker.report = record.positions[0][0];
  delete record.breakBefore;
  record.name = "Test";
  for (const date of ["2026-02-31", ["2026-01-01"]]) {
    expect(() => installSnapshot({ ...snapshot, incidents: {
      ["./" + date + "-test.json"]: JSON.stringify({ ...record, date }),
    } })).toThrow();
  }
});

it("rejects empty fleets and children under leaf fleets", () => {
  for (const [path, yaml] of [
    ["./bad-photo.yaml", "title: Bad\nsummary: Test\nvessels: [{name: Ship, photos: Example.jpg}]"],
    ["./empty.yaml", "title: Empty\nsummary: Test\nvessels: []"],
    ["./tall-ships/hidden.yaml", "title: Hidden\nsummary: Test\nvessels: [{name: Ship}]"],
  ] as const) {
    expect(() => installSnapshot({ ...snapshot, fleets: { ...fleetFiles, [path]: yaml } })).toThrow();
  }
});

it("requires explicit AIS provenance on each replay", () => {
  for (const [path, raw] of Object.entries(incidentFiles)) {
    const ship = JSON.parse(raw);
    delete ship.volunteer;
    delete ship.barentsWatch;
    delete ship.aishubAndAisstream;
    expect(() => installSnapshot({ ...snapshot, incidents: { [path]: JSON.stringify(ship) } })).toThrow();
  }
});
