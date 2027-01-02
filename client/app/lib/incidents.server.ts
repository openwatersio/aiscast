export type Position = [utc: string, knots: number, longitude: number, latitude: number];

export interface Incident {
  name: string;
  id: number;
  date: string;
  kind: string;
  event: string;
  place: string;
  story: string;
  gap: string;
  source: string;
  url: string;
  positions: Position[];
  breakBefore?: string;
  barentsWatch?: boolean;
  volunteer?: boolean;
  aishubAndAisstream?: boolean;
  marker: { label: string; note: string; report: string; location?: [number, number]; source?: string };
}

export function slug(ship: Incident) {
  return ship.date + "-" + ship.name.toLowerCase().replaceAll(" ", "-");
}

function coordinate(x: number, y: number) {
  return Number.isFinite(x) && Math.abs(x) <= 180 && Number.isFinite(y) && Math.abs(y) <= 90;
}

export function parseIncidents(files: Record<string, string>): Incident[] {
  if (!Object.keys(files).length) throw new Error("Empty incident catalog");
  return Object.entries(files).map(([path, text]) => {
    const c: Incident = JSON.parse(text);
    const m = c.marker;
    const invalid = () => new Error("Invalid incident data in " + path);
    if (typeof c.date !== "string" || !/^\d{4}-\d{2}-\d{2}$/.test(c.date) ||
        !Number.isFinite(Date.parse(c.date)) || new Date(c.date).toISOString().slice(0, 10) !== c.date ||
        path !== "./" + slug(c) + ".json" ||
        !/^\d{4}-\d{2}-\d{2}-[a-z0-9-]+$/.test(slug(c)) ||
        [c.volunteer, c.barentsWatch, c.aishubAndAisstream].filter(Boolean).length !== 1 ||
        [c.volunteer, c.barentsWatch, c.aishubAndAisstream].some(flag => flag !== undefined && flag !== true) ||
        !Number.isInteger(c.id) || c.id < 1 || c.id > 999999999 ||
        ![c.name, c.kind, c.event, c.place, c.story, c.gap, c.source, m?.label, m?.note].every(s => typeof s === "string" && s.trim()) ||
        new URL(c.url).protocol !== "https:" ||
        (m.location !== undefined ? !Array.isArray(m.location) || m.location.length !== 2 || !coordinate(...m.location) || !m.source || new URL(m.source).protocol !== "https:" : m.source !== undefined) ||
        !Array.isArray(c.positions) || c.positions.length < 2) throw invalid();
    let last = -Infinity;
    const reports = new Set<string>();
    for (const [utc, speed, x, y] of c.positions) {
      const iso = (utc.includes("T") ? utc : c.date + "T" + utc) + "Z";
      const time = Date.parse(iso);
      if (!Number.isFinite(time) || new Date(time).toISOString() !== iso.replace("Z", ".000Z")) throw invalid();
      if (!(time > last) || reports.has(utc) || !coordinate(x, y) || !Number.isFinite(speed) || speed < 0) throw invalid();
      reports.add(utc);
      last = time;
    }
    if (!reports.has(m.report) || (c.breakBefore && !reports.has(c.breakBefore))) throw invalid();
    return c;
  });
}

export const incidentFiles = import.meta.glob<string>("./*.json", { base: "../../../content/incidents", query: "?raw", import: "default", eager: true });
export let cases = parseIncidents(incidentFiles);

export function installIncidents(next: Incident[]) {
  cases = next;
}
