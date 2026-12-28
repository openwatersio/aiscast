import { describe, expect, it } from "vitest";
import { areaParams, filterParams, filterTest, heardSince, NO_FILTERS } from "./searchFilters";

// A Wednesday afternoon, local time.
const now = new Date(2026, 8, 30, 15, 20, 30);

describe("heardSince", () => {
  it("anchors each window to the local calendar", () => {
    expect(heardSince("any", now)).toBeUndefined();
    expect(heardSince("today", now)).toEqual(new Date(2026, 8, 30));
    expect(heardSince("yesterday", now)).toEqual(new Date(2026, 8, 29));
    expect(heardSince("week", now, 1)).toEqual(new Date(2026, 8, 28));
    expect(heardSince("week", now, 0)).toEqual(new Date(2026, 8, 27));
    expect(heardSince("month", now)).toEqual(new Date(2026, 8, 1));
    expect(heardSince("year", now)).toEqual(new Date(2026, 0, 1));
  });
  it("starts a week today when today is its first day", () => {
    expect(heardSince("week", new Date(2026, 8, 28, 9), 1)).toEqual(new Date(2026, 8, 28));
  });
});

describe("filterParams", () => {
  it("sends nothing without filters", () => {
    expect(filterParams(NO_FILTERS, now)).toBe("");
  });
  it("sends the type's codes and the age", () => {
    const params = new URLSearchParams(filterParams({ ...NO_FILTERS, type: "Sailing & pleasure", heard: "today" }, now));
    expect(params.get("type")).toBe("36,37");
    // 15:20:30 since midnight, to the minute.
    expect(params.get("max_age")).toBe(String((15 * 60 + 21) * 60));
  });
  const view = { origin: [38.97, -76.49] as [number, number], boxes: [[38, 179, 39, 180], [38, -180, 39, -179]] as Array<[number, number, number, number]> };
  it("orders from the origin, anywhere", () => {
    expect(filterParams(NO_FILTERS, now, 1, view)).toBe("around=38.97%2C-76.49");
  });
  it("keeps to the view's boxes in this view", () => {
    const params = new URLSearchParams(filterParams({ ...NO_FILTERS, where: "view" }, now, 1, view));
    expect(params.get("around")).toBe("38.97,-76.49");
    expect(params.getAll("bbox")).toEqual(["38,179,39,180", "38,-180,39,-179"]);
  });
  it("orders by time instead once a Heard window is chosen", () => {
    const params = new URLSearchParams(filterParams({ ...NO_FILTERS, heard: "week" }, now, 1, view));
    expect(params.has("around")).toBe(false);
    expect(params.has("max_age")).toBe(true);
  });
  it("sends no order or box without a map", () => {
    expect(filterParams({ ...NO_FILTERS, where: "view" }, now)).toBe("");
  });
});

describe("areaParams", () => {
  const view = [[38, -77, 39, -76]] as Array<[number, number, number, number]>;
  it("always sends the view, and no order", () => {
    expect(areaParams(NO_FILTERS, now, 1, view)).toBe("bbox=38%2C-77%2C39%2C-76");
  });
  it("holds vessels last heard under way to the Heard window too", () => {
    const params = new URLSearchParams(areaParams({ ...NO_FILTERS, heard: "today" }, now, 1, view));
    expect(params.get("max_age")).toBe(params.get("max_age_moving"));
  });
});

describe("filterTest", () => {
  const positionAt = now.getTime();
  it("matches type ranges and the heard window", () => {
    const test = filterTest({ ...NO_FILTERS, type: "Tugs & pilots", heard: "today" }, now);
    expect(test({ kind: "vessel", shipType: 52, positionAt })).toBe(true);
    expect(test({ kind: "vessel", shipType: 31, positionAt })).toBe(true);
    expect(test({ kind: "vessel", shipType: 80, positionAt })).toBe(false);
    expect(test({ kind: "vessel", shipType: 50, positionAt: new Date(2026, 8, 29, 23).getTime() })).toBe(false);
    expect(test({ kind: "vessel", positionAt })).toBe(false);
  });
  it("keeps a ship type to vessels: a net buoy sending fishing's 30 is gear, not a fishing boat", () => {
    const test = filterTest({ ...NO_FILTERS, type: "Fishing" }, now);
    expect(test({ kind: "vessel", shipType: 30, positionAt })).toBe(true);
    expect(test({ kind: "gear", shipType: 30, positionAt })).toBe(false);
    expect(test({ kind: "aton", shipType: 30, positionAt })).toBe(false);
    expect(new URLSearchParams(filterParams({ ...NO_FILTERS, type: "Fishing" }, now)).get("kind")).toBe("vessel");
    expect(new URLSearchParams(filterParams(NO_FILTERS, now)).get("kind")).toBeNull();
  });
  it("keeps to the view's boxes", () => {
    const view = { boxes: [[38, -77, 39, -76]] as Array<[number, number, number, number]> };
    const test = filterTest({ ...NO_FILTERS, where: "view" }, now, 1, view);
    expect(test({ positionAt, lat: 38.5, lon: -76.5 })).toBe(true);
    expect(test({ positionAt, lat: 40, lon: -76.5 })).toBe(false);
    expect(test({ positionAt })).toBe(false);
  });
  it("passes everything without filters", () => {
    expect(filterTest(NO_FILTERS, now)({ positionAt: 0 })).toBe(true);
  });
});
