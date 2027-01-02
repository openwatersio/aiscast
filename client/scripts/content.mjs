import { globSync, readFileSync } from "node:fs";

function files(directory, pattern) {
  const cwd = new URL("../../content/" + directory + "/", import.meta.url);
  return Object.fromEntries(globSync(pattern, { cwd }).sort().map(path => [
    "./" + path.replaceAll("\\", "/"),
    readFileSync(new URL(path, cwd), "utf8"),
  ]));
}

const incidents = files("incidents", "*.json");
const attribution = {};
for (const [path, raw] of Object.entries(incidents)) {
  const ship = JSON.parse(raw);
  const sources = [ship.barentsWatch, ship.volunteer, ship.aishubAndAisstream];
  if (sources.filter(flag => flag === true).length !== 1) throw new Error("Missing or conflicting AIS credits in " + path);
  const provider = ship.barentsWatch
    ? "Data delivered by BarentsWatch. Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration."
    : ship.volunteer
      ? "Every position in this replay was heard by a volunteer receiver, and is public domain (CC0 1.0)."
      : "AISHub (https://www.aishub.net) and aisstream.io.";
  attribution[path] = "Open Waters AIS (https://openwaters.io/ais/). " + provider;
}

process.stdout.write(JSON.stringify({
  version: 1,
  edition: Number(process.env.GITHUB_RUN_NUMBER ?? 0),
  fleets: files("fleets", "**/*.{yaml,json}"),
  incidents,
  attribution,
}));
