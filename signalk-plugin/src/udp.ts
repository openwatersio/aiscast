// Other AIS networks (MarineTraffic, AISHub and the like) take a station's feed as plain NMEA 0183 over UDP,
// one sentence per datagram, to an address and port they hand out per station.
import { createSocket, type Socket } from "node:dgram";
import { lookup } from "node:dns/promises";
import { isIP } from "node:net";
import { asVDM, fragmentOf, fragments, stripTag, validChecksum } from "./nmea.js";

const RESOLVE_EVERY = 5 * 60_000;
const RESOLVE_RETRY = 60_000;
const ERROR_LOG_EVERY = 60_000;
// AISHub's terms accept only what an AIS receiver heard, so a position built from GPS never goes there. Its
// stations all send to this one host, which members enter by name or by address; the address is looked up
// again while running in case it moves.
const AISHUB_HOST = "data.aishub.net";
const AISHUB_ADDRESS = "144.76.105.244";
const FRAGMENT_OPEN_FOR = 5_000; // a message still missing sentences after this lost one

export interface Endpoint {
  host: string;
  port: number;
}

// The endpoints of a saved config that a datagram can be sent to; the rest are named in the log and left out.
// The file is hand-editable, so nothing about an entry is taken on trust.
export function endpoints(raw: unknown, warn: (msg: string) => void): Endpoint[] {
  if (raw === undefined || raw === null) return [];
  if (!Array.isArray(raw)) {
    warn("ignoring the UDP destinations: not a list");
    return [];
  }
  const out: Endpoint[] = [];
  for (const entry of raw) {
    const e = (entry ?? {}) as { host?: unknown; port?: unknown };
    const host = typeof e.host === "string" ? e.host.trim().toLowerCase() : "";
    const port = e.port;
    const reason =
      !host || /\s/.test(host)
        ? "it needs a host"
        : host.includes(":") // an IPv6 address, or a port pasted in with the host
          ? "the host must be a name or an IPv4 address, with the port in its own field"
          : typeof port !== "number" || !Number.isInteger(port) || port < 1 || port > 65535
            ? "it needs a port from 1 to 65535"
            : null;
    if (reason) {
      warn(`ignoring UDP destination ${JSON.stringify(entry)}: ${reason}`);
      continue;
    }
    if (!out.some((o) => o.host === host && o.port === port)) out.push({ host, port: port as number });
  }
  return out;
}

interface Target extends Endpoint {
  address: string | null; // null until the name resolves; nothing is sent to it meanwhile
  lastError: number;
}

export class UdpOut {
  private socket: Socket | null = null;
  private timers = new Map<Target, NodeJS.Timeout>();
  private readonly targets: Target[];
  private readonly aishub: Target;
  private resolving: Promise<void> = Promise.resolve();
  private sequence = 0;
  // Sequence ids of multi-sentence messages passing through that are not complete yet, and when each
  // began. Ours must differ from them, or a listener joins sentences of two messages.
  private open = new Map<string, number>();

  constructor(
    endpoints: Endpoint[],
    private readonly log: (msg: string) => void = () => {},
    aishub = { host: AISHUB_HOST, address: AISHUB_ADDRESS },
  ) {
    this.aishub = { ...aishub, port: 0, lastError: 0 };
    this.targets = endpoints.map((e) => ({ ...e, address: isIP(e.host) ? e.host : null, lastError: 0 }));
  }

  get count(): number {
    return this.targets.length;
  }

  start(): void {
    if (this.targets.length === 0) return;
    // IPv4, as the networks hand out IPv4 station addresses.
    const socket = createSocket("udp4");
    socket.on("error", (err) => this.log(`UDP socket: ${err.message}`));
    socket.unref();
    this.socket = socket;
    for (const t of [...this.targets, this.aishub]) if (!isIP(t.host)) this.resolve(t);
  }

  private isAishub(t: Target): boolean {
    // The built-in address counts whatever the resolver says: a blocklist or a captive portal can answer anything.
    return /(^|\.)aishub\.net$/.test(t.host) || t.address === AISHUB_ADDRESS || t.address === this.aishub.address;
  }

  stop(): void {
    for (const timer of this.timers.values()) clearTimeout(timer);
    this.timers.clear();
    const socket = this.socket;
    this.socket = null;
    socket?.close();
  }

  // A sentence as these networks expect it: no TAG block, within NMEA's 82 characters, and own ship as a
  // received report (`VDM`), since they read a feed as what a receiver heard and many discard `VDO`.
  // `selfReported` marks a position no AIS radio transmitted, which goes everywhere but AISHub.
  // Returns the sentences as they went out, which differ from the one given when it was rewritten or split;
  // none when it went to no destination.
  send(sentence: string, selfReported = false): string[] {
    const socket = this.socket;
    if (!socket) return [];
    const targets = this.targets.filter((t) => t.address !== null && !(selfReported && this.isAishub(t)));
    if (targets.length === 0) return [];
    const plain = stripTag(sentence).trim(); // a line-oriented source may leave the terminator on
    // Rewriting VDO gives the sentence a fresh checksum, which must not vouch for one damaged on the way in.
    if (!validChecksum(plain)) return [];
    const now = Date.now();
    const passing = fragmentOf(plain);
    if (passing) {
      const id = passing.id.split("/", 1)[0];
      if (passing.last) this.open.delete(id);
      else this.open.set(id, now);
    }
    for (let i = 0; i < 10 && now - (this.open.get(String(this.sequence)) ?? -Infinity) < FRAGMENT_OPEN_FOR; i++) {
      this.sequence = (this.sequence + 1) % 10;
    }
    const parts = fragments(asVDM(plain), this.sequence);
    if (parts.length > 1) this.sequence = (this.sequence + 1) % 10;
    for (const part of parts) {
      for (const t of targets) {
        socket.send(`${part}\r\n`, t.port, t.address!, (err) => {
          if (err) this.error(t, `UDP ${t.host}:${t.port}: ${err.message}`);
        });
      }
    }
    return parts;
  }

  // Names are resolved here and not by each send: a lookup per sentence queues on Node's four-thread pool,
  // and with the boat's link down those lookups hang and stall the file work the offline queue depends on.
  // For the same reason the lookups run one at a time, however many destinations there are.
  private resolve(t: Target): void {
    this.resolving = this.resolving
      .then(() => (this.socket ? lookup(t.host, { family: 4 }) : null))
      .then(
        (found) => {
          if (found) t.address = found.address;
          return RESOLVE_EVERY;
        },
        (err: Error) => {
          // The last known address stays in use: a station's address rarely moves, and DNS fails with the link.
          this.error(t, `UDP ${t.host}: ${err.message}`);
          return RESOLVE_RETRY;
        },
      )
      .then((delay) => {
        if (!this.socket) return;
        const timer = setTimeout(() => this.resolve(t), delay);
        timer.unref();
        this.timers.set(t, timer);
      });
  }

  // A failing destination fails every send, so it gets one line a minute in the log, not one per sentence.
  private error(t: Target, msg: string): void {
    const now = Date.now();
    if (now - t.lastError < ERROR_LOG_EVERY) return;
    t.lastError = now;
    this.log(msg);
  }
}
