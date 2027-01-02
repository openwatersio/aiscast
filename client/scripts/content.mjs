import { globSync, readFileSync } from "node:fs";

function files(directory, pattern) {
  const cwd = new URL("../../content/" + directory + "/", import.meta.url);
  return Object.fromEntries(globSync(pattern, { cwd }).sort().map(path => [
    "./" + path.replaceAll("\\", "/"),
    readFileSync(new URL(path, cwd), "utf8"),
  ]));
}

process.stdout.write(JSON.stringify({
  version: 1,
  fleets: files("fleets", "**/*.{yaml,json}"),
  incidents: files("incidents", "*.json"),
}));
