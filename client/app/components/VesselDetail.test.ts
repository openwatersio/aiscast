import "../lib/fleets.server";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";
import type { VesselFeature } from "../lib/api";
import { meta } from "../routes/vessel";
import { useNearbyStations } from "../lib/useNearbyStations";
import { nearbyPath } from "../lib/slackwater";
import { VesselDetail } from "./VesselDetail";

// The route's station lookup reads the Worker's bindings, which these tests never call.
vi.mock("cloudflare:workers", () => ({ env: {} }));

const ferry: VesselFeature = {
  type: "Feature",
  id: 367720690,
  geometry: null,
  properties: {
    mmsi: 367720690,
    name: "GREY LADY IV",
    kind: "vessel",
    type: 40,
    seen: "2026-10-29T12:00:00Z",
    source: "aishub",
    station: "aishub",
    msg_type: "ShipStaticData",
  },
};

describe("ferry vessel pages", () => {
  it("identifies a changed ferry radio from the stream's IMO while its record loads", () => {
    const descriptors = meta({ loaderData: {
      mmsi: 316999999, name: "COASTAL CELEBRATION", kind: "vessel", type: 60, imo: 9332779, feature: Promise.resolve(undefined),
    } } as Parameters<typeof meta>[0]);
    expect(descriptors).toContainEqual({ title: "COASTAL CELEBRATION ferry tracker | Open Waters AIS" });
  });

  it.each([
    { mmsi: 366929710, name: "COHO", particulars: { service: "Passenger (Inspected)" } },
    { mmsi: 316001251, name: "QUEEN OF COWICHAN", particulars: { service: "FERRY" } },
    { mmsi: 230000001, name: "REGISTERED FERRY", particulars: { service: "FERRY" } },
    { mmsi: 230000002, name: "TYPED FERRY", particulars: { ship_type: "car ferry" } },
  ])("offers Slackwater only as a page element for $name", (properties) => {
    const feature: VesselFeature = { ...ferry, id: properties.mmsi, properties: { ...ferry.properties, ...properties, type: 60 } };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: properties.mmsi, feature }),
    ));
    // A plain page element: no pitch to the reader, and the app as one quiet link.
    expect(html).not.toMatch(/Riding this ferry|Heading out on the water/);
    expect(html).toContain('href="https://slackwater.xyz/?ref=ais-ferry" target="_blank" rel="noopener noreferrer"');
    expect(html.match(/>Get Slackwater<\/a>/g)).toHaveLength(1);
    expect(html.indexOf('aria-label="Slackwater"')).toBeLessThan(html.indexOf(">Particulars<"));
    const descriptors = meta({ loaderData: { mmsi: properties.mmsi, name: properties.name, feature } } as Parameters<typeof meta>[0]);
    expect(JSON.stringify(descriptors)).not.toMatch(/Slackwater|slackwater/);
  });

  it.each([70, 80, 52, 60, undefined])("counts the handoff as a vessel's on an unverified non-ferry page (type %s)", (type) => {
    const feature: VesselFeature = { ...ferry, id: 230000003, properties: { ...ferry.properties, mmsi: 230000003, name: "TEST SHIP", type } };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: feature.properties.mmsi, feature }),
    ));
    // The link carries no position, so the copy speaks of the reader's coast, not the vessel's.
    expect(html).toContain("Tides and currents for your coast:");
    expect(html).toContain('href="https://slackwater.xyz/?ref=ais-vessel" target="_blank" rel="noopener noreferrer"');
    expect(html).toContain(">Get Slackwater</a>");
    const descriptors = meta({ loaderData: { mmsi: feature.properties.mmsi, name: "TEST SHIP", feature } } as Parameters<typeof meta>[0]);
    expect(JSON.stringify(descriptors)).not.toMatch(/Slackwater|slackwater/);
  });

  const testShip: VesselFeature = { ...ferry, id: 230000003, properties: { ...ferry.properties, mmsi: 230000003, name: "TEST SHIP", type: 70 } };
  const crofton = { kind: "tide" as const, name: "Crofton", url: "https://openwaters.io/tides/en/ca/bc/crofton/" };
  const porlier = { kind: "current" as const, name: "Porlier Pass", url: "https://openwaters.io/currents/en/ca/bc/porlier-pass/" };

  it("draws the nearest tide with Slackwater's widget, linked to its station page, then links it and the others by name", () => {
    const stations = [{ ...crofton, id: "ticon/crofton_bc-7450-can-meds" }, porlier];
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: testShip.properties.mmsi, feature: testShip, stations }),
    ));
    expect(html).toContain(">Tides nearby</h2>");
    // The server render holds the widget's placeholder; the browser asks the tides API for the curve.
    const busy = html.indexOf('aria-busy="true"');
    expect(busy).toBeGreaterThan(html.indexOf(">Tides nearby</h2>"));
    // The widget is no link's content, so a reader hears its tide rather than a link's name...
    expect(html.slice(0, busy)).not.toMatch(/<a [^>]*>(?:(?!<\/a>).)*$/s);
    // ...and a link laid over it opens its station's page for a pointer, hidden from the
    // keyboard and from screen readers, which take the station's own link below.
    expect(html.slice(busy)).toMatch(/^[^]*?<a href="https:\/\/openwaters\.io\/tides\/en\/ca\/bc\/crofton\/" target="_blank" rel="noopener noreferrer" aria-hidden="true" tabindex="-1" class="absolute inset-0"><\/a>/);
    // Its station's name is a link a page without scripts shows, ahead of the rest.
    expect(html.indexOf(">Tides: Crofton</a>")).toBeGreaterThan(busy);
    expect(html.indexOf(">Tides: Crofton</a>")).toBeLessThan(html.indexOf(">Currents: Porlier Pass</a>"));
    expect(html).toContain('<li><a href="https://openwaters.io/currents/en/ca/bc/porlier-pass/" target="_blank" rel="noopener noreferrer" class="flex min-h-8');
    expect(html).toContain('href="https://slackwater.xyz/?ref=ais-vessel"');
  });

  it("links the Slackwater station pages near the vessel by name, at their own addresses, when none can be drawn", () => {
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: testShip.properties.mmsi, feature: testShip, stations: [crofton, porlier] }),
    ));
    expect(html).not.toContain("aria-busy");
    // Each its own line, a 32 px tap target that reads as a list rather than spaced-out buttons.
    expect(html).toContain('<li><a href="https://openwaters.io/tides/en/ca/bc/crofton/" target="_blank" rel="noopener noreferrer" class="flex min-h-8');
    expect(html).toContain(">Tides: Crofton</a>");
    expect(html).toContain(">Currents: Porlier Pass</a>");
    // A name and a link copy none of a station's data, so its notice stays on the station page the link opens.
    expect(html).not.toMatch(/slackwater-database|Source:/);
    // The app link stays, for a reader who wants more than these stations.
    expect(html).toContain('href="https://slackwater.xyz/?ref=ais-vessel"');
  });

  it("keeps server station links while the next cell loads", () => {
    function Probe({ lat }: { lat: number }) {
      return useNearbyStations(123456789, [crofton], nearbyPath(48.61, -123), nearbyPath(lat, -123))?.[0]?.name ?? null;
    }
    expect(renderToStaticMarkup(createElement(Probe, { lat: 48.611 }))).toBe("Crofton");
    expect(renderToStaticMarkup(createElement(Probe, { lat: 48.62 }))).toBe("Crofton");
  });

  it("links to the current directory in the server render", () => {
    const stations = [crofton, { ...porlier, directory: { name: "British Columbia, Canada", attribution: "GeoNames" } }];
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: testShip.properties.mmsi, feature: testShip, stations }),
    ));
    expect(html).toContain('href="https://openwaters.io/currents/en/ca/bc/"');
    expect(html).toContain("Browse current stations in British Columbia, Canada");
    expect(html).toContain("Location credits");
    expect(html).toContain("GeoNames");
    expect(html).not.toContain('href="https://openwaters.io/tides/en/ca/bc/"');
  });

  it("heads a card of current stations alone as currents, not tides", () => {
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: testShip.properties.mmsi, feature: testShip, stations: [porlier] }),
    ));
    expect(html).toContain(">Currents nearby</h2>");
    expect(html).not.toContain("Tides nearby");
  });

  it("offers only the app, in one line, when no station is near", () => {
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: testShip.properties.mmsi, feature: testShip, stations: [] }),
    ));
    expect(html).not.toContain("Tides nearby");
    expect(html.match(/slackwater\.xyz/g)).toHaveLength(1);
  });

  it.each(["gear", "aton", "base", "sar"] as const)("does not offer Slackwater on a %s page", (kind) => {
    const feature: VesselFeature = { ...ferry, properties: { ...ferry.properties, kind } };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: feature.properties.mmsi, feature }),
    ));
    expect(html).not.toMatch(/slackwater\.xyz/);
  });

  it.each([9332779, 9876543])("uses the same IMO check in visible content and metadata (%s)", (imo) => {
    const feature: VesselFeature = {
      ...ferry,
      id: 316011409,
      properties: { ...ferry.properties, mmsi: 316011409, imo, name: "COASTAL CELEBRATION", type: 60, particulars: { service: "PASSENGER" } },
    };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: 316011409, feature }),
    ));
    const descriptors = meta({ loaderData: { mmsi: 316011409, name: "COASTAL CELEBRATION", feature } } as Parameters<typeof meta>[0]);
    const confirmed = imo === 9332779;
    expect(html.includes("BC Ferries")).toBe(confirmed);
    expect(html.includes("Ferry · type 60")).toBe(confirmed);
    expect(descriptors).toContainEqual({ title: confirmed ? "COASTAL CELEBRATION ferry tracker | Open Waters AIS" : "COASTAL CELEBRATION, passenger ship: live AIS position" });
    if (confirmed) expect(html).toContain('href="https://www.bcferries.com/on-the-ferry/our-fleet/coastal-celebration/CEL_"');
  });

  it("shows the ENI between the IMO and the call sign, and nothing without one", () => {
    const render = (extra: object) => {
      const feature: VesselFeature = {
        ...ferry,
        id: 244650946,
        properties: { ...ferry.properties, mmsi: 244650946, name: "RHEINSTERN", type: 79, imo: 9241061, callsign: "PE1234", ...extra },
      };
      return renderToStaticMarkup(createElement(MemoryRouter, null, createElement(VesselDetail, { mmsi: 244650946, feature })));
    };
    expect(render({ eni: "02103547" })).toContain("MMSI 244650946 · IMO 9241061 · ENI 02103547 · Call sign PE1234");
    expect(render({})).not.toContain("ENI ");
  });

  it("shows a registry's credit even when the source has no public URL", () => {
    const feature: VesselFeature = {
      ...ferry,
      id: 316001251,
      properties: {
        ...ferry.properties,
        mmsi: 316001251,
        name: "QUEEN OF COWICHAN",
        type: 60,
        particulars: { service: "FERRY" },
        provenance: { service: "tc" },
        sources: {
          tc: { credit: "Transport Canada vessel registry", license: "OGL-Canada-2.0" },
          wikidata: { credit: "Wikidata", license: "CC0-1.0", url: "https://www.wikidata.org/wiki/Q6719949" },
        },
      },
    };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: feature.properties.mmsi, feature }),
    ));
    expect(html).toContain("Transport Canada vessel registry");
    expect(html).toContain("Transport Canada vessel registry (OGL-Canada-2.0)");
    expect(html).toContain('href="https://www.wikidata.org/wiki/Q6719949"');
    expect(html).not.toContain(">Wikipedia<");
  });

  it("renders the ferry identity and official service link in the initial HTML", () => {
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: ferry.properties.mmsi, feature: ferry }),
    ));
    expect(html).toContain("Ferry · type 40");
    expect(html).toContain('href="https://www.hylinecruises.com/nantucket-ferry/"');
    expect(html.replace(/<[^>]*>/g, "")).toContain("Hy-Line Cruises ferry serving Hyannis–Nantucket.");
  });

  it("passes enrichment through to search and sharing metadata", () => {
    const feature: VesselFeature = {
      ...ferry,
      id: 230000001,
      properties: { ...ferry.properties, mmsi: 230000001, name: "TEST SHIP", particulars: { ship_type: "car ferry", operator: "Example Ferries" } },
    };
    const descriptors = meta({ loaderData: { mmsi: 230000001, name: "TEST SHIP", feature } } as Parameters<typeof meta>[0]);
    expect(descriptors).toContainEqual({ title: "TEST SHIP ferry tracker | Open Waters AIS" });
    expect(descriptors).toContainEqual({ property: "og:title", content: "TEST SHIP ferry tracker | Open Waters AIS" });
    expect(descriptors).toContainEqual({ name: "description", content: expect.stringContaining("is a ferry") });
    expect(descriptors).not.toContainEqual({ name: "description", content: expect.stringContaining("Example Ferries") });
    expect(descriptors).toContainEqual({ tagName: "link", rel: "canonical", href: "https://openwaters.io/ais/vessels/230000001-test-ship" });
  });

  it("keeps the generic title for a passenger ship without a ferry identity", () => {
    const feature: VesselFeature = {
      ...ferry,
      id: 230000001,
      properties: { ...ferry.properties, mmsi: 230000001, name: "TEST SHIP", type: 60 },
    };
    const descriptors = meta({ loaderData: { mmsi: 230000001, name: "TEST SHIP", feature } } as Parameters<typeof meta>[0]);
    expect(descriptors).toContainEqual({ title: "TEST SHIP, passenger ship: live AIS position | Open Waters AIS" });
    expect(descriptors).toContainEqual({ property: "og:title", content: "TEST SHIP, passenger ship: live AIS position | Open Waters AIS" });
  });
});

describe("correcting vessel details", () => {
  it.each([undefined, { ship_type: "survey vessel" }])("links vessels to the Wikidata guide with or without particulars", (particulars) => {
    const feature: VesselFeature = { ...ferry, properties: { ...ferry.properties, particulars } };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: feature.properties.mmsi, feature }),
    ));
    expect(html).toContain('href="https://openwaters.io/ais/wikidata/"');
    expect(html).toContain(">Correct vessel details</a>");
  });

  it.each(["gear", "aton", "base", "sar"] as const)("does not suggest vessel edits for %s", (kind) => {
    const feature: VesselFeature = { ...ferry, properties: { ...ferry.properties, kind } };
    const html = renderToStaticMarkup(createElement(MemoryRouter, null,
      createElement(VesselDetail, { mmsi: feature.properties.mmsi, feature }),
    ));
    expect(html).not.toContain("/ais/wikidata/");
  });
});
