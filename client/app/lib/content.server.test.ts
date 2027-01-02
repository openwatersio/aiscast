import { execFileSync } from "node:child_process";
import { expect, it, vi } from "vitest";
import { fleetFiles, getFleet } from "./fleets.server";
import { cases, incidentFiles } from "./incidents.server";
import { installSnapshot, refreshContent, type Snapshot } from "./content.server";

const snapshot: Snapshot = { version: 1, fleets: fleetFiles, incidents: incidentFiles };

it("publishes exactly the files validated by the client", () => {
  const encoded = execFileSync(process.execPath, ["scripts/content.mjs"], { encoding: "utf8", maxBuffer: 16 * 1024 * 1024 });
  expect(JSON.parse(encoded)).toEqual(snapshot);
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
  const [path, raw] = Object.entries(next.incidents)[0]!;
  next.incidents[path] = JSON.stringify({ ...JSON.parse(raw), story: "New evidence" });
  next.fleets["./added.yaml"] = "title: Added\nsummary: New fleet\nvessels: []";
  const request = vi.fn()
    .mockResolvedValueOnce(Response.json(next, { headers: { etag: '"v2"' } }))
    .mockResolvedValueOnce(new Response(null, { status: 304 }));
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
    expect(getFleet("added")?.title).toBe("Added");
  } finally {
    installSnapshot(snapshot);
    vi.useRealTimers();
    vi.unstubAllGlobals();
  }
});
