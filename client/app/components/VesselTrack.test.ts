import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { LoadedTrack } from "../lib/useTrack";
import { VesselTrack } from "./VesselTrack";

const day = 24 * 3600e3;
const track = (trackFrom?: number): LoadedTrack => ({
  from: 0,
  to: day,
  live: false,
  breaks: new Set(),
  gap: 0,
  coords: [],
  times: [],
  sog: [],
  attribution: {},
  trackFrom,
});

/** Whether the Earlier button is disabled on a page ending `end`. */
function earlierDisabled(firstSeen: number | undefined, loaded: LoadedTrack | undefined, end: number) {
  const html = renderToStaticMarkup(
    createElement(VesselTrack, {
      mmsi: 366000001,
      track: loaded,
      loading: false,
      failure: undefined,
      range: { span: 24, end },
      firstSeen,
      onRangeChange: () => undefined,
    }),
  );
  return /<button[^>]*aria-label="Earlier"[^>]*>/.exec(html)?.[0].includes(" disabled=\"\"");
}

describe("VesselTrack's Earlier button", () => {
  const firstSeen = Date.UTC(2026, 7, 20, 16, 57);
  const archive = Date.UTC(2025, 9, 2, 8, 30);
  const aug21 = Date.UTC(2026, 7, 22); // the page of 21 August, which starts after first_seen

  it("stops at first_seen when the archives hold nothing earlier", () => {
    expect(earlierDisabled(firstSeen, track(undefined), aug21)).toBe(false);
    expect(earlierDisabled(firstSeen, track(undefined), Date.UTC(2026, 7, 21))).toBe(true) // the page holding first_seen;
  });

  it("pages back into the archives, which first_seen leaves out, and stops where they begin", () => {
    expect(earlierDisabled(firstSeen, track(archive), aug21)).toBe(false);
    expect(earlierDisabled(firstSeen, track(archive), Date.UTC(2025, 9, 4))).toBe(false);
    expect(earlierDisabled(firstSeen, track(archive), Date.UTC(2025, 9, 3))).toBe(true);
  });

  it("falls back to first_seen while the track is not loaded", () => {
    expect(earlierDisabled(firstSeen, undefined, aug21)).toBe(false);
  });
});
