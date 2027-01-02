import type { VesselParticulars } from "./api";
import type { FleetVessel } from "./fleets.server";
export interface FerryIdentity {
  operator?: string;
  service?: string;
  url?: string;
}

export interface FerryVessel {
  mmsi: number;
  imo?: number;
  name?: string;
  kind?: string;
  particulars?: Pick<VesselParticulars, "ship_type" | "service" | "operator">;
}

export type FerryEntry = FleetVessel & FerryIdentity;
export let entries: FerryEntry[] = [];
const byMmsi = new Map<number, FerryEntry>();
const byImo = new Map<number, FerryEntry>();

export function setFerries(next: FerryEntry[]) {
  if (entries === next) return;
  entries = next;
  byMmsi.clear();
  byImo.clear();
  for (const entry of entries) {
    if (entry.mmsi) byMmsi.set(entry.mmsi, entry);
    if (entry.imo) byImo.set(entry.imo, entry);
  }
}

const FERRY_TYPES = new Set([
  "ferry",
  "passenger ferry",
  "car ferry",
  "vehicle ferry",
  "train ferry",
  "railway ferry",
  "high-speed ferry",
  "double-ended ferry",
  "ro-ro ferry",
  "ro-ro passenger ferry",
  "roll-on/roll-off passenger ship",
  "cruise ferry",
]);

export function matchesFerryRoster(verified: FleetVessel, v: FerryVessel): boolean {
  if (v.kind && v.kind !== "vessel") return false;
  const name = v.name?.trim().toUpperCase();
  // MMSIs are reissued; a name and any reported IMO must still agree with the roster.
  return Boolean((v.mmsi === verified.mmsi || (v.imo && v.imo === verified.imo)) && name &&
    !(v.imo && verified.imo && v.imo !== verified.imo) &&
    [verified.name, verified.ais_name].some((alias) => alias?.trim().toUpperCase() === name));
}

export function ferryIdentity(v: FerryVessel): FerryIdentity | undefined {
  if (v.kind && v.kind !== "vessel") return undefined;
  const verified = (v.imo && byImo.get(v.imo)) || byMmsi.get(v.mmsi);
  if (verified && matchesFerryRoster(verified, v)) return verified;
  for (const type of [v.particulars?.ship_type, v.particulars?.service]) {
    if (type && FERRY_TYPES.has(type.trim().toLowerCase().replace(/[‐‑‒–—]/g, "-"))) {
      // Enrichment can retain a former operator; current service copy needs a verified entry.
      return {};
    }
  }
  return undefined;
}
