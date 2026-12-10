import { env } from "cloudflare:workers";
import {
  CLASS_LABELS,
  flagName,
  isValidImo,
  isVolunteer,
  shipClass,
  stationCounted,
  stationCardPath,
  stationTitle,
  vesselCardPath,
  vesselDimensions,
  volunteerReceiver,
} from "./ais";
import { ApiUnavailable, getStations, getStats, getVessel, type ApiAuth, type Station, type Stats, type VesselProps } from "./api";
import { edgeCached, notGetOrHead } from "./edge.server";
import { coverKey, coverPhoto, fleetCardPath, getFleet, vesselCount, type Fleet } from "./fleets.server";
import { ferryIdentity } from "./ferries";
import { fileTitle, type Photo } from "./media";
import { firstPhotoOf, namedPhotos } from "./media.server";

/**
 * The image a shared link unfurls with, in the layout of the network's own card: a title, a line
 * under it, and up to three numbers. Pages without one share the default card, openwaters.io/og/ais.png.
 */
export interface ShareCardProps {
  title: string;
  subtitle?: string;
  /** What the numbers cover, over them: "Last 24 hours". */
  period?: string;
  stats: Array<{ value: string; label: string }>;
  /** A photo to show behind the text in place of the map, as a data URL. */
  background?: string;
  /** The background photo's credit, which its licence asks for wherever it shows. */
  credit?: Credit;
}

export async function shareCard(props: ShareCardProps): Promise<Response> {
  try {
    const card = await env.OG.fetch("https://og.internal/render", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ...props, layout: "ais" }),
    });
    if (card.ok) return new Response(card.body, card);
    await card.body?.cancel();
    console.error("OG service returned", card.status);
  } catch (error) {
    console.error("OG service unavailable", error);
  }
  return new Response("Card unavailable", { status: 503, headers: { "Cache-Control": "no-store" } });
}

/**
 * `/ais/stations/<id>.png`, a station's card, answers with the id; any other path with undefined.
 * An id with a "." or ".." segment, which "%2F" can spell, is not a card: its cache key would resolve
 * to another station's, or out of the cards altogether. No station id has one.
 */
export function stationCardId(pathname: string): string | undefined {
  const m = /^\/ais\/stations\/(.+)\.png$/.exec(pathname);
  if (!m) return undefined;
  let id: string;
  try {
    id = decodeURIComponent(m[1]!);
  } catch {
    return undefined;
  }
  return id.split("/").some((s) => s === "." || s === "..") ? undefined : id;
}

const n = (v: number) => v.toLocaleString("en-US");

/** What a station's card says: its title, what it is and where, and its last 24 hours. */
export function stationCardProps(st: Station): ShareCardProps {
  const title = stationTitle(st);
  const counted = stationCounted(st);
  let subtitle = isVolunteer(st.source) ? "Volunteer receiver" : "Data feed";
  if (st.near && title !== `Near ${st.near}`) subtitle += ` near ${st.near}`;
  return {
    title,
    subtitle,
    period: "Last 24 hours",
    // Without its vessel counts, its messages, which are always counted.
    stats: counted
      ? [
          { value: n(st.vessels_24h ?? st.vessels), label: "vessels" },
          { value: n(st.vessels_exclusive_24h ?? 0), label: "unique vessels" },
        ]
      : [{ value: compact.format(st.events.last_24h), label: "messages" }],
  };
}

/**
 * Whether the station list carries its stations' 24-hour vessel counts. A server without ClickHouse
 * has none, and one just started, or unable to read ClickHouse, has none yet: every station's counts
 * read 0. An older server sends no `vessels_24h` at all, and its 30-minute `vessels` says nothing of
 * the 24 hours. No network that heard messages heard no vessels, so then the cards leave the counts
 * out rather than show 0 vessels for the hour they are kept, and longer in the copies link previews keep.
 */
export function countsKnown(stations: Station[]): boolean {
  const heard = stations.some((s) => s.events.last_24h > 0);
  return !heard || stations.some((s) => (s.vessels_24h ?? 0) > 0);
}

/**
 * The station's card, a 404 for a station the API does not know, or a 503 when it cannot say. The
 * station comes from the list, a few KB, rather than its own answer, which carries every vessel it
 * last heard: 18 MB for AISHub.
 */
export async function stationCard(auth: ApiAuth, id: string): Promise<Response> {
  // A receiver's tagged path is the receiver, as its page redirects.
  const receiver = volunteerReceiver(id);
  if (receiver) return new Response(null, { status: 301, headers: { Location: `/ais${stationCardPath(receiver)}` } });
  const stations = await getStations(auth);
  // An empty list, as in the seconds after the server starts, is an outage, not a station unheard.
  if (!stations?.length) return unavailable();
  const st = stations.find((s) => s.station === id);
  if (!st) return new Response("Not found", { status: 404 });
  return shareCard(stationCardProps(st));
}

/** The vessel a card path names, `/ais/vessels/<mmsi>.png`, or undefined for any other path. */
export function vesselCardMmsi(pathname: string): number | undefined {
  const m = /^\/ais\/vessels\/(\d{1,9})\.png$/.exec(pathname);
  const mmsi = m ? Number(m[1]) : 0;
  return mmsi > 0 ? mmsi : undefined;
}

const unavailable = () => new Response("The AIS API is unavailable", { status: 503, headers: { "retry-after": "60" } });

/** Facts that don't change by the minute, for the hour a card is kept: its size, year built, voyage draught, then its numbers. */
export function vesselCardProps(p: VesselProps): ShareCardProps {
  // Gear has no hull to size: whatever it sends, as a net buoy's 10 m square placeholder, describes no vessel.
  const size = p.kind === "gear" ? undefined : vesselDimensions(
    p.to_bow != null ? { toBow: p.to_bow, toStern: p.to_stern ?? 0, toPort: p.to_port ?? 0, toStarboard: p.to_starboard ?? 0 } : undefined,
    p.length,
    p.beam,
  );
  const built = p.particulars?.year_built;
  const stats = [
    ...(size ? [{ value: `${n(size.length)} m`, label: "length" }, { value: `${n(size.beam)} m`, label: "beam" }] : []),
    ...(built ? [{ value: String(built), label: "built" }] : []),
    ...(p.draught ? [{ value: `${p.draught.toFixed(1)} m`, label: "draught" }] : []),
    { value: String(p.mmsi), label: "MMSI" },
    // Only an IMO that passes its check digit: AIS static data carries a fair share of mistyped ones.
    ...(isValidImo(p.imo) ? [{ value: String(p.imo), label: "IMO" }] : []),
  ].slice(0, 3);
  // "Other" says nothing about a vessel, so its line is only the flag, or nothing.
  const cls = shipClass(p.kind, p.type);
  const subtitle = [ferryIdentity(p) ? "Ferry" : cls !== "other" ? CLASS_LABELS[cls] : undefined, flagName(p.flag)].filter(Boolean).join(" · ");
  return { title: p.name ?? `MMSI ${p.mmsi}`, subtitle: subtitle || undefined, stats };
}

/** A vessel's card, a 404 for an MMSI the network has never heard, or a 503 when the API cannot say. */
export async function vesselCard(auth: ApiAuth, mmsi: number): Promise<Response> {
  let feature;
  try {
    feature = await getVessel(auth, mmsi);
  } catch (e) {
    if (e instanceof ApiUnavailable) return unavailable();
    throw e;
  }
  if (!feature) return new Response("Not found", { status: 404 });
  return shareCard(vesselCardProps(feature.properties));
}

const DAY_S = 86400;
const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 });

/** The network's last 24 hours: vessels and messages from its stats, and the volunteer stations heard in them. */
export function networkCardProps(stats: Stats, stations: Station[]): ShareCardProps {
  return {
    title: "Network status",
    subtitle: "Live AIS from government feeds, aggregators, and volunteer receivers",
    period: "Last 24 hours",
    stats: [
      ...(stats.vessels.last_24h != null ? [{ value: n(stats.vessels.last_24h), label: "vessels" }] : []),
      { value: compact.format(stats.events.last_24h), label: "messages" },
      // Stations are the volunteer receivers, as on the station list's card; feeds are counted there.
      { value: n(stations.filter((s) => s.last_age_s < DAY_S && isVolunteer(s.source)).length), label: "stations" },
    ],
  };
}

export async function networkCard(auth: ApiAuth): Promise<Response> {
  // Its numbers come from the stats and the stations' last messages, not their vessel counts. An empty
  // list, as in the seconds after the server starts, is answered as an outage, which is not kept.
  const [stats, stations] = await Promise.all([getStats(auth), getStations(auth)]);
  if (!stats || !stations?.length) return unavailable();
  return shareCard(networkCardProps(stats, stations));
}

/**
 * The last 24 hours of the station list, with nothing counted twice: the feeds and the volunteer
 * stations heard, and the vessels that only one of them heard.
 */
export function stationsCardProps(stations: Station[]): ShareCardProps {
  const heard = stations.filter((s) => s.last_age_s < DAY_S);
  const volunteers = heard.filter((s) => isVolunteer(s.source)).length;
  return {
    title: "Receiving stations",
    subtitle: "Volunteer receivers and data feeds in the open AIS network",
    period: "Last 24 hours",
    stats: [
      { value: n(heard.length - volunteers), label: "feeds" },
      { value: n(volunteers), label: "stations" },
      ...(countsKnown(stations) ? [{ value: n(heard.reduce((sum, s) => sum + (s.vessels_exclusive_24h ?? 0), 0)), label: "vessels" }] : []),
    ],
  };
}

export async function stationsCard(auth: ApiAuth): Promise<Response> {
  const stations = await getStations(auth);
  // An empty list, as in the seconds after the server starts, is answered as an outage, which is not kept.
  if (!stations?.length) return unavailable();
  return shareCard(stationsCardProps(stations));
}

/**
 * `/ais/fleets.png`, the Fleets page's card, or `/ais/fleets/<id>.png`, a fleet's or a group's, answers
 * with the fleet's id, "" for the Fleets page; any other path with undefined. A fleet id is lowercase
 * words and dashes in folders, so nothing else is a fleet's card.
 */
export function fleetCardId(pathname: string): string | undefined {
  const m = /^\/ais\/fleets(?:\/([a-z0-9-]+(?:\/[a-z0-9-]+)*))?\.png$/.exec(pathname);
  return m ? (m[1] ?? "") : undefined;
}

/** What a fleet's card says: its title, its summary's first sentence, which fits the card's two lines, and how many. */
export function fleetCardProps(fleet: Fleet): ShareCardProps {
  const count = (k: number, one: string) => ({ value: n(k), label: k === 1 ? one : `${one}s` });
  const vessels = count(vesselCount(fleet), "vessel");
  return {
    title: fleet.title,
    subtitle: /^.*?[.!?](?=\s|$)/.exec(fleet.summary)?.[0] ?? fleet.summary,
    stats: fleet.sections ? [vessels] : [count(fleet.children.length, "fleet"), vessels],
  };
}

// Wikimedia asks every client to name itself.
const USER_AGENT = "aiscast-web/1.0 (https://openwaters.io/ais/; hello@openwaters.io)";

/** A photo's credit on a card: its licence's address without the scheme, as its artist when that is a URL. */
interface Credit {
  artist: string;
  license: string;
  licenseUrl?: string;
}

/** How long a fleet's card waits for its photo, all told, before it is drawn over the map. */
export const COVER_WAIT_MS = 2500;

/**
 * The fleet's cover photo, as its card shows it: the photo it names, else its cover vessel's first on
 * Commons, as a data URL for the renderer, with its credit, and whether it is the photo the fleet names.
 * Undefined when it does not come within COVER_WAIT_MS, so a slow Wikimedia never holds up or fails a card.
 */
export async function fleetCover(
  fleet: Fleet,
  requestUrl: string,
): Promise<{ data: string; credit: Credit; named: boolean } | undefined> {
  const deadline = AbortSignal.timeout(COVER_WAIT_MS);
  const late = new Promise<undefined>((resolve) => deadline.addEventListener("abort", () => resolve(undefined)));
  // A photo the renderer can draw, or undefined when its image does not come, so the next is tried.
  const load = async (photo: Photo | undefined) => {
    if (!photo) return undefined;
    const res = await fetch(photo.thumb, { headers: { "user-agent": USER_AGENT }, signal: deadline }).catch(() => undefined);
    const type = res?.headers.get("content-type") ?? "";
    if (!res?.ok || !/^image\/(jpeg|png)/.test(type)) return undefined;
    const bytes = new Uint8Array(await res.arrayBuffer());
    if (bytes.length > 2_000_000) return undefined;
    let bin = "";
    for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
    const short = (url: string) => url.replace(/^https?:\/\/(www\.)?|\/$/g, "");
    return {
      data: `data:${type.split(";")[0]};base64,${btoa(bin)}`,
      credit: { artist: short(photo.artist), license: photo.license, licenseUrl: photo.licenseUrl && short(photo.licenseUrl) },
    };
  };
  const lookup = (async () => {
    const named = coverPhoto(fleet);
    const fromName = named ? await load((await namedPhotos([named], requestUrl))[fileTitle(named)]).catch(() => undefined) : undefined;
    if (fromName) return { ...fromName, named: true };
    const key = coverKey(fleet);
    const fromVessel = key ? await load(await firstPhotoOf(key, requestUrl, COVER_WAIT_MS)) : undefined;
    return fromVessel && { ...fromVessel, named: false };
  })().catch(() => undefined);
  return Promise.race([lookup, late]);
}

/**
 * A fleet's card, over its cover photo when it has one, or a 404 for a fleet there is not. A card
 * drawn without the photo it should have, the one the fleet names or else its cover vessel's, is kept
 * for 15 minutes rather than the hour, so a slow Commons on the first request does not set it for an hour.
 */
export async function fleetShareCard(id: string, requestUrl: string): Promise<Response> {
  const fleet = getFleet(id);
  if (!fleet) return new Response("Not found", { status: 404 });
  const cover = await fleetCover(fleet, requestUrl);
  const card = await shareCard({ ...fleetCardProps(fleet), background: cover?.data, credit: cover?.credit });
  if (card.ok && (coverPhoto(fleet) ? !cover?.named : !cover && coverKey(fleet))) card.headers.set("Cache-Control", "public, max-age=900");
  return card;
}

/** A card's numbers cover 24 hours, so an hour old is fresh enough for a link preview. */
const CARD_TTLS = { 200: 3600, 301: 3600, 404: 300 };

/** The card a path names, by its canonical path within the app, and how to draw it. */
function cardFor(url: URL, auth: ApiAuth): { path: string; make: () => Promise<Response> } | undefined {
  const pathname = url.pathname;
  const fleet = fleetCardId(pathname);
  if (fleet != null) return { path: fleetCardPath(fleet), make: () => fleetShareCard(fleet, url.href) };
  if (pathname === "/ais/network.png") return { path: "/network.png", make: () => networkCard(auth) };
  if (pathname === "/ais/stations.png") return { path: "/stations.png", make: () => stationsCard(auth) };
  const mmsi = vesselCardMmsi(pathname);
  if (mmsi != null) return { path: vesselCardPath(mmsi), make: () => vesselCard(auth, mmsi) };
  const id = stationCardId(pathname);
  if (id != null) return { path: stationCardPath(id), make: () => stationCard(auth, id) };
  return undefined;
}

/**
 * The answer to a card's path, or undefined for any other path. A card is kept at the edge by its
 * canonical path, so every spelling of one station's or vessel's path shares one card.
 */
export function serveCard(
  request: Request,
  url: URL,
  auth: ApiAuth,
  cache: Cache,
  waitUntil: (p: Promise<unknown>) => void,
): Promise<Response> | undefined {
  const card = cardFor(url, auth);
  if (!card) return undefined;
  const refused = notGetOrHead(request);
  if (refused) return Promise.resolve(refused);
  return edgeCached(cache, `${url.origin}/ais${card.path}`, CARD_TTLS, waitUntil, card.make);
}
