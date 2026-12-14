import { createRequire } from "node:module";

const { version } = createRequire(import.meta.url)("../package.json") as { version: string };

// Sent with the token request and the stream connection, so a network can tell which software its stations run.
export const USER_AGENT = `signalk-aiscast/${version}`;
