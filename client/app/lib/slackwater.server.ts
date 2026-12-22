/**
 * The Slackwater station pages near a vessel, from the index openwaters.io publishes beside
 * its sitemaps. Linking them from vessel pages gives crawlers paths into station pages that
 * nothing else links to.
 */

import { env } from "cloudflare:workers";
import { directoryPath, nonblank, isStationId, type NearbyStation } from "./slackwater";

export type { NearbyStation };

const ORIGIN = "https://openwaters.io";
const INDEX_URL = `${ORIGIN}/tides/_app/stations.json`;

/** Past this, a station describes some other water than the vessel's. */
const REACH_KM = 50;

// The index changes when the station database does, a few times a month. openwaters.io serves it
// as a static asset in about a tenth of a second and asks for revalidation on every fetch, so the
// edge keeps no copy of its own; an isolate keeps its parsed copy for six hours. After a failure
// an isolate goes five minutes without asking and keeps linking its last copy, for a day at most,
// since past that its paths may have moved. A fetch gets ten seconds and a page waits two at most,
// so an index too slow for one page still arrives for the next.
const KEEP_MS = 6 * 3_600_000;
const STALE_MS = 24 * 3_600_000;
const RETRY_MS = 5 * 60_000;
const FETCH_MS = 10_000;
const WAIT_MS = 2_000;

// As the Worker's other outbound requests name themselves.
const USER_AGENT = "aiscast-web/1.0 (https://openwaters.io/ais/; hello@openwaters.io)";

export type StationKind = NearbyStation["kind"];

/**
 * The parts of a `/stations.json` entry a vessel page uses. The index also points each station at
 * its attribution notice; the one station whose predictions a vessel page draws is credited by the
 * widget that draws them, and the others it shows only as a name and a link (docs/policy.md, the
 * Slackwater row).
 */
export interface IndexedStation {
  /** The database ID the tides API takes. An index published before it carried IDs has none. */
  id?: string;
  kind: StationKind;
  /** False for a station the tides API has no predictions for, as CHS's. */
  predictions?: boolean;
  path: string;
  name: string;
  latitude: number;
  longitude: number;
}

export interface StationIndex {
  origin: string;
  directories?: Record<string, string>;
  directoryAttribution?: string;
  stations: IndexedStation[];
}

// The site's own station URLs. The origin is ours, never the index's, so a bad index can only
// ever point at an openwaters.io path.
const STATION_PATH = /^\/(tides|currents)\/en\/[a-z0-9-]+(\/[a-z0-9-]+)*\/$/;

function km(lat1: number, lon1: number, lat2: number, lon2: number): number {
  const rad = Math.PI / 180;
  const dLat = (lat2 - lat1) * rad;
  const dLon = (lon2 - lon1) * rad;
  const a = Math.sin(dLat / 2) ** 2 + Math.cos(lat1 * rad) * Math.cos(lat2 * rad) * Math.sin(dLon / 2) ** 2;
  return 12_742 * Math.asin(Math.min(1, Math.sqrt(a)));
}

/** A tide station the widget can draw: one the tides API predicts, by an ID the widget takes. */
const drawable = (s: IndexedStation) => s.kind === "tide" && s.predictions === true && typeof s.id === "string" && isStationId(s.id);

// Eight reaches more stations in busy passages without widening the 50 km radius.
const LISTED = 8;

/**
 * The stations within reach, nearest first, led by the nearest tide station the tides API can
 * predict, which alone carries its `id` for the widget to draw. Without one, the list is only links.
 * The nearest current station stays in the list however many tide stations are nearer.
 */
export function nearestStations(index: StationIndex, lat: number, lon: number): NearbyStation[] {
  const near = index.stations
    .filter((s) => STATION_PATH.test(s.path))
    .map((station) => ({ station, km: km(lat, lon, station.latitude, station.longitude) }))
    .filter((s) => s.km <= REACH_KM)
    .sort((a, b) => a.km - b.km)
    .map((s) => s.station)
    // One link a page, should the index ever list a page twice: the entry the widget can draw.
    .filter((s, _, all) => s === (all.find((t) => t.path === s.path && drawable(t)) ?? all.find((t) => t.path === s.path)));
  const headline = near.find(drawable);
  const current = near.find((s) => s.kind === "current");
  const listed = [...(headline ? [headline] : []), ...near.filter((s) => s !== headline)].slice(0, LISTED);
  if (current && !listed.includes(current)) listed.splice(-1, 1, current);
  // Use a published place name, never infer the vessel's jurisdiction from its position.
  const guide = current ?? listed[0];
  const place = guide && index.directories?.[directoryPath(guide.path)];
  const attribution = index.directoryAttribution;
  return listed.map((s) => ({
    kind: s.kind, name: s.name, url: `${ORIGIN}${s.path}`,
    ...(s === headline ? { id: s.id } : {}),
    ...(s === guide && nonblank(place) && nonblank(attribution) ? { directory: { name: place, attribution } } : {}),
  }));
}

const isStation = (s: unknown): s is IndexedStation => {
  const e = s as Partial<IndexedStation> | null;
  return (e?.kind === "tide" || e?.kind === "current") && typeof e.path === "string"
    // A tide station's page is under /tides/, a current station's under /currents/.
    && e.path.startsWith(e.kind === "tide" ? "/tides/" : "/currents/")
    && typeof e.name === "string" && e.name.trim() !== ""
    && Number.isFinite(e.latitude) && Number.isFinite(e.longitude);
};

/** The usable entries of whatever the index answered, or nothing when none are. */
function readIndex(body: unknown): StationIndex | undefined {
  const listed = (body as { stations?: unknown } | null)?.stations;
  const stations = Array.isArray(listed) ? listed.filter(isStation) : [];
  // Entries this can't read mean the index changed its format, which nothing else would show.
  const unread = (Array.isArray(listed) ? listed.length : 0) - stations.length;
  if (unread) console.warn(`slackwater: stations.json has ${unread} of ${Array.isArray(listed) ? listed.length : 0} entries this can't read`);
  if (!stations.length) {
    console.warn("slackwater: stations.json has no usable stations");
    return undefined;
  }
  // Linked but never drawn: an index without IDs, or with a shape of them this doesn't take.
  if (!stations.some(drawable)) console.warn("slackwater: stations.json has no tide station the widget can draw");
  const { directories, directoryAttribution } = body as StationIndex;
  if (directories !== undefined && (!nonblank(directoryAttribution) ||
    !stations.every(s => nonblank(directories?.[directoryPath(s.path)])))) {
    console.warn("slackwater: stations.json has incomplete directory names or attribution");
  }
  return { origin: ORIGIN, stations, directories, directoryAttribution };
}

async function fetchIndex(): Promise<StationIndex | undefined> {
  try {
    // Through the stations Worker's binding: a plain fetch to openwaters.io from this Worker
    // reaches the website Worker, which has no such file and answers 404. The browser tests bind
    // a fixture in its place (e2e/stations-worker).
    const res = await env.STATIONS.fetch(INDEX_URL, { headers: { "user-agent": USER_AGENT }, signal: AbortSignal.timeout(FETCH_MS) });
    if (!res.ok) {
      console.warn(`slackwater: stations.json answered ${res.status}`);
      return undefined;
    }
    return readIndex(await res.json());
  } catch (e) {
    // Slackwater down, slow, or answering with something else: the vessel page goes on without it.
    console.warn(`slackwater: stations.json failed: ${e instanceof Error ? e.message : String(e)}`);
    return undefined;
  }
}

/** Gives up waiting on `work` after `ms`, without needing it to settle. */
function within<T>(work: Promise<T>, ms: number): Promise<T | undefined> {
  return new Promise<T | undefined>((resolve, reject) => {
    const timer = setTimeout(() => resolve(undefined), ms);
    work.then(resolve, reject).finally(() => clearTimeout(timer));
  });
}

let ready: { index: StationIndex; fetchedAt: number } | undefined;
let pending: { started: number; index: Promise<StationIndex | undefined> } | undefined;
let quietUntil = 0;

/** The last copy, while it is young enough to link from. */
const lastCopy = (now: number) => (ready && now - ready.fetchedAt < STALE_MS ? ready.index : undefined);

/**
 * The index, and the fetch that refreshes it, which `keepAlive` (the Worker's `waitUntil`) carries
 * past the response of the page that started it, so a fetch too slow for one page lands for the next.
 */
async function stationIndex(keepAlive: (work: Promise<unknown>) => void): Promise<StationIndex | undefined> {
  const now = Date.now();
  if (ready && now - ready.fetchedAt < KEEP_MS) return ready.index;
  if (now < quietUntil) return lastCopy(now);
  // Pages share one fetch, each behind its own two-second wait. Should the Worker cancel one
  // anyway, it never settles, so past its own ten seconds it is given up on and the next page
  // starts another.
  if (!pending || now - pending.started > FETCH_MS) {
    const index = fetchIndex();
    const entry = { started: now, index };
    pending = entry;
    keepAlive(index.then((found) => {
      if (pending !== entry) return;
      pending = undefined;
      if (found) {
        ready = { index: found, fetchedAt: Date.now() };
        quietUntil = 0;
      } else {
        quietUntil = Date.now() + RETRY_MS;
      }
    }));
  }
  // A copy past six hours still links well while it refreshes, so a page waits only when it has none.
  return lastCopy(now) ?? (await within(pending.index, WAIT_MS));
}

/**
 * The Slackwater station pages near a position: none when none is within reach, and undefined
 * when the index couldn't be had in time, so a page can ask to be kept for less. Never throws.
 */
export async function slackwaterStations(
  lat: number,
  lon: number,
  keepAlive: (work: Promise<unknown>) => void = () => {},
): Promise<NearbyStation[] | undefined> {
  const index = await stationIndex(keepAlive);
  return index ? nearestStations(index, lat, lon) : undefined;
}

// At most two decimals, as the page sends (nearbyPath): one answer a kilometre, and no finer grid to walk.
const POSITION = /^(-?\d{1,2}(?:\.\d{1,2})?),(-?\d{1,3}(?:\.\d{1,2})?)$/;

/**
 * GET /ais/vessels/slackwater/:at, where `at` is `lat,lon`: the stations near a position as
 * `{ stations }`, for a vessel page whose server render brought none. The browser keeps an answer for an hour.
 * When the index can't be had, a 503 that nothing keeps, so the next page asks again.
 */
export async function nearbyResponse(at: string, keepAlive: (work: Promise<unknown>) => void): Promise<Response> {
  const m = POSITION.exec(at);
  const lat = m ? Number(m[1]) : NaN;
  const lon = m ? Number(m[2]) : NaN;
  if (!(Math.abs(lat) <= 90 && Math.abs(lon) <= 180)) {
    return new Response("Not a position", { status: 400, headers: { "Cache-Control": "no-store" } });
  }
  const stations = await slackwaterStations(lat, lon, keepAlive);
  if (!stations) return Response.json({ stations: [] }, { status: 503, headers: { "Cache-Control": "no-store" } });
  return Response.json({ stations }, { headers: { "Cache-Control": "public, max-age=3600" } });
}

/** Drops the isolate's copy of the index. For tests. */
export function forgetStationIndex() {
  ready = undefined;
  pending = undefined;
  quietUntil = 0;
}
