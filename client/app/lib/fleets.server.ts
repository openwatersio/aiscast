import { setFerries } from "./ferries";
import { load } from "js-yaml";
import { mediaKey } from "./media";

/** One vessel in a fleet. Without an MMSI it is listed but cannot be found on the map. */
export interface FleetVessel {
  name: string;
  mmsi?: number;
  imo?: number;
  /** Observed AIS spelling, including radio-name truncation. */
  ais_name?: string;
  /** Usual service, independent of the vessel's current sailing. */
  service?: string;
  subtitle?: string;
  note?: string;
  /** Wikimedia Commons file names, such as interiors, shown with the vessel. */
  photos?: string[];
  /** Label to URL, such as where the vessel's identity or ownership was checked. */
  links?: Record<string, string>;
}

export interface FleetSection {
  title?: string;
  subtitle?: string;
  /** The image of who the section is, such as a YouTube channel's avatar, from scripts/youtube-avatars.mjs. */
  avatar?: string;
  links?: Record<string, string>;
  vessels: FleetVessel[];
}

/**
 * A fleet, which lists vessels, or a group of fleets, which is a folder with an index.yaml.
 * Its id is its path under fleets/, which is its URL under /fleets: `cruise-ships/royal-caribbean`.
 * The root group, the Fleets page itself, has the id "".
 */
export interface Fleet {
  id: string;
  title: string;
  summary: string;
  description?: string;
  /** The name of the vessel whose photo covers the fleet; the first vessel with an MMSI otherwise. */
  cover?: string;
  /** Wikimedia Commons file names that head the fleet's page and cover its card, ahead of `cover`. */
  photos?: string[];
  /** Where the fleet's members come from, label to URL: `Wikidata: https://www.wikidata.org/wiki/Q929872`. */
  source?: Record<string, string>;
  reviewed?: string;
  /** A fleet's vessels. A group has none. */
  sections?: FleetSection[];
  /** A group's fleets and groups, the most vessels first. */
  children: string[];
}

// Parsed here, on the server, so the YAML parser stays out of the browser's bundle.
export const fleetFiles = import.meta.glob<string>("./**/*.{yaml,json}", { base: "../../../content/fleets", query: "?raw", import: "default", eager: true });

const parentOf = (id: string) => id.slice(0, Math.max(0, id.lastIndexOf("/")));

// Keep an in-flight render on its original edition during a refresh.
const catalog = new WeakMap<Fleet, Map<string, Fleet>>();

export function buildFleets(files: Record<string, string>) {
  const byId = new Map<string, Fleet>([["", { id: "", title: "Fleets", summary: "Collections of notable vessels, on the map.", children: [] }]]);
  for (const [path, text] of Object.entries(files).sort(([a], [b]) => a.localeCompare(b))) {
    if (path.endsWith("/index.json")) throw new Error(`${path}: groups use index.yaml`);
    const id = path.slice("./".length).replace(/\.(yaml|json)$/, "").replace(/(^|\/)index$/, "");
    const parsed = load(text) as Omit<Fleet, "id" | "children"> & { vessels?: FleetVessel[] };
    // Both come from where the file is, not from what it says.
    if ("id" in parsed || "children" in parsed) throw new Error(`fleets/${id}: id and children are not keys a fleet sets`);
    const { vessels, sections, ...rest } = parsed;
    if (vessels && sections) throw new Error(`${path}: list vessels or sections, not both`);
    const group = path.endsWith("/index.yaml");
    // A group's cover and photos are its first fleet's.
    if (group && (vessels || sections || "cover" in parsed || "photos" in parsed || "source" in parsed))
      throw new Error(`fleets/${id}/index.yaml: a group gives only a title, summary and description`);
    if (byId.has(id)) throw new Error(`${path}: duplicate fleet id ${id}`);
    byId.set(id, { ...rest, id, children: [], ...(group ? {} : { sections: sections ?? [{ vessels: vessels ?? [] }] }) });
  }
  for (const f of byId.values()) {
    catalog.set(f, byId);
    if (!f.id) continue;
    const parent = byId.get(parentOf(f.id));
    if (!parent || parent.sections) throw new Error(`fleets/${parentOf(f.id)}/index.yaml is missing`);
    parent.children.push(f.id);
  }

  for (const f of byId.values()) {
    const vessels = fleetVessels(f);
    for (const { photos } of [f, ...vessels]) {
      if (photos !== undefined && (!Array.isArray(photos) || photos.some(name => typeof name !== "string"))) {
        throw new Error("Expected a list of photos in " + f.id);
      }
    }
    const radios = vessels.flatMap(v => v.mmsi ? [v.mmsi] : []);
    if (!/^(?:[a-z0-9-]+(?:\/[a-z0-9-]+)*)?$/.test(f.id) ||
        ![f.title, f.summary, ...vessels.map(v => v.name)].every(v => typeof v === "string" && v.trim()) ||
        !(f.sections ? vessels.length : f.children.length) || new Set(radios).size !== radios.length ||
        radios.some(id => !Number.isInteger(id) || id <= 0 || id > 999999999)) {
      throw new Error("Invalid fleet " + f.id);
    }
    for (const links of [f.source, ...(f.sections ?? []).map(s => s.links), ...vessels.map(v => v.links)]) {
      for (const url of Object.values(links ?? {})) {
        if (new URL(url).protocol !== "https:") throw new Error("Invalid fleet link in " + f.id);
      }
    }
  }

  // Each group's fleets, the biggest first.
  for (const f of byId.values()) f.children.sort((a, b) => vesselCount(byId.get(b)!) - vesselCount(byId.get(a)!) || a.localeCompare(b));

  const FLEETS: Fleet[] = [...byId.values()];

  // The fleets each vessel is in, by MMSI, for its page's cards.
  const byMmsi = new Map<number, string[]>();
  for (const f of FLEETS)
    for (const v of fleetVessels(f))
      if (v.mmsi && !byMmsi.get(v.mmsi)?.includes(f.id)) byMmsi.set(v.mmsi, [...(byMmsi.get(v.mmsi) ?? []), f.id]);

  if (FLEETS.length < 2) throw new Error("Empty fleet catalog");
  const ferries = FLEETS.filter(f => f.id.startsWith("ferries/")).flatMap(f =>
    fleetVessels(f).map(({ name, ais_name, imo, mmsi, service, links }) => ({
      name, ais_name, imo, mmsi, service, operator: f.title,
      url: links?.["Official vessel"] ?? f.source?.[f.title],
    })),
  );
  return { byId, byMmsi, FLEETS, ferries };
}

const initial = buildFleets(fleetFiles);
let { byId, byMmsi } = initial;
export let { FLEETS } = initial;
setFerries(initial.ferries);

export function installFleets(next: ReturnType<typeof buildFleets>) {
  ({ byId, byMmsi, FLEETS } = next);
  setFerries(next.ferries);
}

export function fleetsWith(mmsi: number): Fleet[] {
  return (byMmsi.get(mmsi) ?? []).map((id) => byId.get(id)!);
}

/** The avatars of a fleet's sections, or of every fleet in a group, in order. */
function avatars(fleet: Fleet): string[] {
  if (fleet.sections) return fleet.sections.flatMap((s) => s.avatar ?? []);
  return fleet.children.flatMap((id) => avatars(catalog.get(fleet)!.get(id)!));
}

/** What a fleet's card shows: FleetCardData. */
export function fleetCard(fleet: Fleet) {
  const count = fleet.sections ? vesselCount(fleet) : fleet.children.length;
  return {
    path: fleetPath(fleet.id),
    title: fleet.title,
    summary: fleet.summary,
    cover: coverKey(fleet),
    photo: coverPhoto(fleet),
    avatars: avatars(fleet).slice(0, 8),
    count: `${count} ${fleet.sections ? "vessel" : "fleet"}${count === 1 ? "" : "s"}`,
  };
}

export function getFleet(id: string): Fleet | undefined {
  return byId.get(id);
}

/** The fleet's URL path, under the /ais/ basename. */
export function fleetPath(id: string): string {
  return id ? `/fleets/${id}` : "/fleets";
}

/** Where the fleet's back button goes: the group it is in, or the map for the Fleets page. */
export function parentPath(id: string): string {
  return id ? fleetPath(parentOf(id)) : "/vessels";
}

/** How many vessels a fleet has, or the fleets under a group, each counted once though it is in several. */
export function vesselCount(fleet: Fleet): number {
  const all = (f: Fleet): FleetVessel[] => (f.sections ? fleetVessels(f) : f.children.flatMap((id) => all(catalog.get(fleet)!.get(id)!)));
  return new Set(all(fleet).map((v) => v.mmsi ?? `name:${v.name}`)).size;
}

/** A fleet's share card, the PNG its page names as og:image: `/fleets.png` for the Fleets page itself. */
export function fleetCardPath(id: string): string {
  return `${fleetPath(id)}.png`;
}

export function fleetVessels(fleet: Fleet): FleetVessel[] {
  return fleet.sections?.flatMap((s) => s.vessels) ?? [];
}

/** The media key of the fleet's cover photo, as useMedia takes it. A group takes its first fleet's. */
export function coverKey(fleet: Fleet): string | undefined {
  if (!fleet.sections) {
    for (const child of fleet.children) {
      const key = coverKey(catalog.get(fleet)!.get(child)!);
      if (key) return key;
    }
    return undefined;
  }
  const tracked = fleetVessels(fleet).filter((v) => v.mmsi);
  const v = tracked.find((v) => v.name === fleet.cover) ?? tracked[0];
  return v?.mmsi ? mediaKey(v.imo, v.mmsi) : undefined;
}

/**
 * Every Commons file a fleet's page shows: its own photos and its vessels', or for a group, the
 * first photo of each fleet it shows as a card.
 */
export function photoNames(fleet: Fleet): string[] {
  if (!fleet.sections) return fleet.children.flatMap((id) => coverPhoto(catalog.get(fleet)!.get(id)!) ?? []);
  return [...(fleet.photos ?? []), ...fleetVessels(fleet).flatMap((v) => v.photos ?? [])];
}

/** The Commons file that covers a fleet's card: its first photo, or for a group, its first fleet's. */
export function coverPhoto(fleet: Fleet): string | undefined {
  if (fleet.sections) return fleet.photos?.[0];
  for (const child of fleet.children) {
    const name = coverPhoto(catalog.get(fleet)!.get(child)!);
    if (name) return name;
  }
  return undefined;
}
