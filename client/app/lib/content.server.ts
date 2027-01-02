import { buildFleets, installFleets } from "./fleets.server";
import { parseIncidents, installIncidents } from "./incidents.server";

export interface Snapshot {
  version: 1;
  edition: number;
  fleets: Record<string, string>;
  incidents: Record<string, string>;
}

export function installSnapshot(data: Snapshot) {
  if (data.version !== 1) throw new Error("Unsupported content version");
  const fleets = buildFleets(data.fleets);
  const incidents = parseIncidents(data.incidents);
  installFleets(fleets);
  installIncidents(incidents);
}

let edition = -1;
let nextCheck = 0;
let etag: string | null = null;

// A Worker isolate keeps its last validated edition, starting with the checkout
// it was built from. Never share a pending fetch across Worker requests.
export async function refreshContent() {
  if (Date.now() < nextCheck) return;
  nextCheck = Date.now() + 60_000;
  try {
    const response = await fetch("https://openwatersio.github.io/aiscast/content-v1.json", {
      headers: etag ? { "If-None-Match": etag } : {},
      signal: AbortSignal.timeout(3000),
    });
    if (response.status === 304) return;
    if (!response.ok) throw new Error("Content HTTP " + response.status);
    const data = await response.json<Snapshot>();
    if (!Number.isSafeInteger(data.edition) || data.edition < edition) return;
    installSnapshot(data);
    edition = data.edition;
    etag = response.headers.get("etag");
  } catch (error) {
    console.error("Keeping previous AIS content", error);
  }
}
