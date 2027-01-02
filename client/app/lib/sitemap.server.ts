import { cases, slug } from "./incidents.server";
import { isVolunteer, vesselPath, volunteerReceiver } from "./ais";
import { ApiUnavailable, getSitemapPages, getSitemapVessels, getStations, type ApiAuth } from "./api";
import { FLEETS, fleetPath } from "./fleets.server";
import { SITE } from "./meta";

/**
 * The sitemaps live beside the pages they list, as the protocol asks: a sitemap may only list
 * URLs under its own directory. The index lists the app's pages and stations in one file and
 * the vessels in as many as the server's pages, up to 50,000 URLs each. A vessels file is
 * named by the MMSI prefix its vessels share, so a vessel stays in the same file however the
 * list around it changes. The files have their own name, sitemap-vessels-mmsi-, so none
 * reuses an address that once held a numbered page of other vessels.
 */
export const SITEMAP_INDEX = "/ais/sitemap.xml";
const PAGES_SITEMAP = "/ais/sitemap-pages.xml";
// A ship's MMSI starts 2 to 7 and has nine digits, the first three its country's MID, so a
// prefix has three to nine.
const VESSELS_SITEMAP = /^\/ais\/sitemap-vessels-mmsi-([2-7]\d{2,8})\.xml$/;

/** The app's own pages. They change with the network, not on a date worth stating. */
const appPages = () => ["/vessels", "/stations", "/network", "/incidents/", ...cases.map(c => "/incidents/" + slug(c) + "/"), ...FLEETS.map((f) => fleetPath(f.id))];

/** A station unheard for this long is a page about a receiver that has gone quiet. */
const STATION_MAX_AGE_S = 30 * 24 * 3600;

const ENTITIES: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&apos;" };
const xml = (s: string) => s.replace(/[&<>"']/g, (c) => ENTITIES[c] ?? c);

function entry(tag: "url" | "sitemap", loc: string, lastmod?: string) {
  return `<${tag}><loc>${xml(loc)}</loc>${lastmod ? `<lastmod>${xml(lastmod)}</lastmod>` : ""}</${tag}>`;
}

function document(root: "urlset" | "sitemapindex", entries: string[]) {
  return new Response(
    `<?xml version="1.0" encoding="UTF-8"?>\n<${root} xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">\n${entries.join("\n")}\n</${root}>\n`,
    { headers: { "Content-Type": "application/xml; charset=utf-8" } },
  );
}

export function isSitemap(pathname: string) {
  return pathname === SITEMAP_INDEX || pathname === PAGES_SITEMAP || VESSELS_SITEMAP.test(pathname);
}

/**
 * The sitemap at `pathname`, which isSitemap has matched. A 404 for a vessels file the index
 * does not list, and a 503 when the API does not answer, which a crawler retries.
 */
export async function sitemap(pathname: string, auth: ApiAuth): Promise<Response> {
  try {
    if (pathname === SITEMAP_INDEX) {
      const { pages } = await getSitemapPages(auth);
      // A prefix no file can be named by would list a file that answers 404 for the hour the index is kept.
      const bad = pages.find((p) => !VESSELS_SITEMAP.test(`/ais/sitemap-vessels-mmsi-${p.prefix}.xml`));
      if (bad) throw new ApiUnavailable(`/sitemap/vessels: prefix ${bad.prefix}`);
      return document("sitemapindex", [
        entry("sitemap", `${SITE}/sitemap-pages.xml`),
        ...pages.map((p) => entry("sitemap", `${SITE}/sitemap-vessels-mmsi-${p.prefix}.xml`, p.lastmod)),
      ]);
    }
    if (pathname === PAGES_SITEMAP) {
      // Undefined is an outage; an empty list is a server that has not heard a station yet.
      const stations = await getStations(auth);
      if (!stations) throw new ApiUnavailable("/v1/stations: no answer");
      return document("urlset", [
        ...appPages().map((path) => entry("url", `${SITE}${path}`)),
        // A volunteer's receiver is a person's own station, often on their boat or at home, so
        // the sitemap does not list it, nor one reaching us through a peer node, which is
        // always a volunteer's. Its page is as it was for anyone who follows a link.
        ...stations
          .filter((st) => st.last_age_s <= STATION_MAX_AGE_S && !isVolunteer(st.source) && !volunteerReceiver(st.station) && !st.source.startsWith("peer:"))
          .map((st) => entry("url", `${SITE}/stations/${st.station}`, st.last_seen)),
      ]);
    }
    const prefix = VESSELS_SITEMAP.exec(pathname)?.[1];
    // The server answers 404 for a prefix that is not one of its pages.
    const vessels = prefix ? await getSitemapVessels(auth, prefix) : undefined;
    if (!vessels) return new Response("Not found", { status: 404 });
    return document(
      "urlset",
      vessels.map((v) => entry("url", `${SITE}${vesselPath(v.mmsi, v.name)}`, v.lastmod)),
    );
  } catch (e) {
    if (!(e instanceof ApiUnavailable)) throw e;
    console.error(e);
    return new Response("The AIS API is unavailable", { status: 503, headers: { "Retry-After": "300" } });
  }
}
