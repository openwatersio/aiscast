import { createSocket, type Socket } from "node:dgram";
import { mkdir, readdir, readFile, writeFile } from "node:fs/promises";
import { createPublicKey, verify } from "node:crypto";
import { join } from "node:path";
import { FullSignalK, type Delta, type Plugin } from "@signalk/server-api";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mintMessage } from "../src/identity.js";
import { tagged } from "../src/nmea.js";
import createPlugin, { type Config, stationPageHelp } from "../src/index.js";
import { endpoints, UdpOut } from "../src/udp.js";
import { fakeApp, type FakeApp } from "./fake-app.js";
import { startFakeServer, type FakeServer } from "./fake-server.js";

const VDM = "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"; // MMSI 227006760, position report
const VDM2 = "!BSVDM,1,1,,B,13noH:00000H@P@RSPEakGK@0D33,0*43"; // MMSI 258857000, position report
const VDO = "!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23";
const STATIC = "!AIVDM,1,1,,A,H3noH:1@E=B1HE=<Dh000000000,2*46"; // MMSI 258857000, class B static report
const TYPE5 = [
  "!AIVDM,2,1,3,A,53HOI:02@GCdI77;?@1@E=B1HE=<Dh0000000016<Pj::4000D0PC52CClQ@,0*09",
  "!AIVDM,2,2,3,A,00000000000,2*27",
]; // MMSI 227006760, class A static and voyage data
const STATIC_B = "!AIVDM,1,1,,A,H3noH:4U0000000<1ijkl00`5220,0*13"; // MMSI 258857000, class B static report part B

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
async function until(cond: () => boolean | Promise<boolean>, ms = 5000): Promise<void> {
  const end = Date.now() + ms;
  while (!(await cond())) {
    if (Date.now() > end) throw new Error("condition not met");
    await sleep(20);
  }
}

let server: FakeServer;
let app: FakeApp;
let plugin: Plugin;

// The sentences one queue segment holds, newline-delimited as the uplink writes them.
async function lines(name: string): Promise<string[]> {
  const text = await readFile(join(app.dataDir, "queue", name), "utf8");
  return text === "" ? [] : text.slice(0, -1).split("\n");
}

function start(config: Partial<Config> = {}): Promise<void> {
  plugin = createPlugin(app);
  plugin.start({ advanced: { server: server.url }, ...config }, () => {});
  return until(() => server.clients.length > 0);
}

beforeEach(async () => {
  server = await startFakeServer();
  app = fakeApp({ "navigation.position": { value: { latitude: 59.9, longitude: 10.7 } } });
});

afterEach(async () => {
  await plugin?.stop?.();
  await server.close();
});

describe("identity", () => {
  it("creates a keypair once and mints a personal token for it with a signed request", async () => {
    await start();
    const jwk = JSON.parse(await readFile(join(app.dataDir, "identity.json"), "utf8"));
    expect(jwk.crv).toBe("Ed25519");
    expect(server.keyRequests).toHaveLength(1);
    const req = server.keyRequests[0] as { pubkey: string; ts: number; sig: string; vessel_name: string };
    expect(req.pubkey).toBe(jwk.x);
    expect(Math.abs(req.ts - Date.now() / 1000)).toBeLessThan(10);
    const pub = createPublicKey({ key: { kty: "OKP", crv: "Ed25519", x: jwk.x }, format: "jwk" });
    expect(verify(null, mintMessage(jwk.x, req.ts, false, "", req.vessel_name), pub, Buffer.from(req.sig, "base64url"))).toBe(true);
    expect(Buffer.from(jwk.x, "base64url")).toHaveLength(32);
    await plugin.stop!();

    await start(); // same key, cached token: no second /v1/keys call
    expect(server.keyRequests).toHaveLength(1);
    expect(JSON.parse(await readFile(join(app.dataDir, "identity.json"), "utf8")).x).toBe(jwk.x);
  });

  it("names the station after the boat while own-ship sharing is on, minting again when that changes", async () => {
    app.self.name = "CERULEAN";
    await start();
    expect(server.keyRequests.at(-1)).toMatchObject({ vessel_name: "CERULEAN" });
    await plugin.stop!();

    await start(); // same name: the cached token stands
    expect(server.keyRequests).toHaveLength(1);
    await plugin.stop!();

    app.self.name = "CERULEAN II";
    await start();
    await until(() => server.keyRequests.length === 2);
    expect(server.keyRequests.at(-1)).toMatchObject({ vessel_name: "CERULEAN II" });
    await plugin.stop!();

    await start({ share: { ownShip: false } }); // private: the name is cleared
    await until(() => server.keyRequests.length === 3);
    expect(server.keyRequests.at(-1)).toMatchObject({ vessel_name: "" });
    expect(server.keyRequests).toHaveLength(3);
  });

  it("sends and signs the vessel name with line breaks and extra spaces collapsed, as aiscast stores it", async () => {
    app.self.name = " CERULEAN\r\n  II\t";
    await start();
    await until(() => server.keyRequests.length === 1);
    const req = server.keyRequests[0] as { pubkey: string; ts: number; sig: string; vessel_name: string };
    expect(req.vessel_name).toBe("CERULEAN II");
    const pub = createPublicKey({ key: { kty: "OKP", crv: "Ed25519", x: req.pubkey }, format: "jwk" });
    expect(verify(null, mintMessage(req.pubkey, req.ts, false, "", "CERULEAN II"), pub, Buffer.from(req.sig, "base64url"))).toBe(true);
    await until(async () => (await readdir(app.dataDir)).includes("token.json"));
    await plugin.stop!();

    await start(); // the cached token was minted with the same name: no second request
    expect(server.keyRequests).toHaveLength(1);
  });

  it("drops a byte-order mark at either end of the vessel name", async () => {
    app.self.name = "\uFEFFCERULEAN\uFEFF\u0085";
    await start();
    expect(server.keyRequests.at(-1)).toMatchObject({ vessel_name: "CERULEAN" });
  });

  it("keeps a token cached with the same vessel name spaced differently", async () => {
    const jwk = JSON.parse(JSON.stringify((await import("node:crypto")).generateKeyPairSync("ed25519").privateKey.export({ format: "jwk" })));
    await writeFile(join(app.dataDir, "identity.json"), JSON.stringify(jwk));
    const cached = { token: "ak1.cached", exp: 0, pubkey: jwk.x, server: server.url, signed: true, vesselName: "CERULEAN  II" };
    await writeFile(join(app.dataDir, "token.json"), JSON.stringify(cached));
    app.self.name = "CERULEAN  II";
    await start();
    expect(server.keyRequests).toHaveLength(0);
  });

  it("replaces a token minted before requests were signed, once", async () => {
    const jwk = JSON.parse(JSON.stringify((await import("node:crypto")).generateKeyPairSync("ed25519").privateKey.export({ format: "jwk" })));
    await writeFile(join(app.dataDir, "identity.json"), JSON.stringify(jwk));
    await writeFile(join(app.dataDir, "token.json"), JSON.stringify({ token: "ak1.old", exp: 0, pubkey: jwk.x, server: server.url }));
    await start();
    expect(server.keyRequests).toHaveLength(1);
    await plugin.stop!();
    await start();
    expect(server.keyRequests).toHaveLength(1);
  });

  it("mints again until the server confirms it checked the signature", async () => {
    server.keysSigned = false; // a server from before signed requests: it ignores sig and issues a token anyway
    await start();
    await plugin.stop!();
    await start();
    await until(() => server.keyRequests.length === 2);
    await plugin.stop!();

    server.keysSigned = true; // the server is upgraded
    await start();
    // The fake server counts a request before it answers, so wait for the plugin to save the confirmed token.
    await until(async () => {
      const saved = await readFile(join(app.dataDir, "token.json"), "utf8").catch(() => "{}");
      try {
        return JSON.parse(saved).signed === true;
      } catch {
        return false; // caught mid-write
      }
    });
    await plugin.stop!();
    await start(); // confirmed: the cached token stands
    await sleep(100);
    expect(server.keyRequests).toHaveLength(3);
  });

  it("keeps receiving without a token when the server cannot mint one", async () => {
    server.keysStatus = 501;
    await start();
    expect(app.errors[0]).toMatch(/No token/);
    await server.waitForFrame((f) => f.type === "subscribe");
  });
});

describe("uplink", () => {
  it("publishes targets and own ship as received with a c: TAG block, ignoring non-AIS sentences", async () => {
    await start();
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", VDO);
    app.emit("nmea0183", "$GPRMC,123519,A,4807.038,N,01131.000,E,022.4,084.4,230394,003.1,W*6A");
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect(f.nmea).toHaveLength(2);
    expect((f.nmea as string[])[0]).toMatch(new RegExp(`^\\\\c:\\d{13}\\*[0-9A-F]{2}\\\\${VDM.replace(/[*?]/g, "\\$&")}$`));
    expect((f.nmea as string[])[1]).toContain(VDO);
    await sleep(50);
    expect(server.frames.filter((f) => f.type === "publish")).toHaveLength(1);
  });

  it("keeps own ship private when that switch is off", async () => {
    await start({ share: { ownShip: false } });
    app.emit("nmea0183", VDO);
    app.emit("nmea0183", VDM);
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect((f.nmea as string[]).map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([VDM]);
  });

  it("shares a position report built from Signal K when asked, tagged s:self, independent of the transponder switch", async () => {
    await start({ share: { ownShip: false, position: true } });
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect((f.nmea as string[])[0]).toMatch(/^\\s:self,c:\d{13}\*[0-9A-F]{2}\\!AIVDO,/);
  });

  it("queues to disk while offline and replays oldest-first on reconnect", async () => {
    await start();
    const port = Number(new URL(server.url).port);
    await server.close();
    await until(() => server.clients.length === 0);
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", VDM2);
    await sleep(100);
    // segments are written on a timer; force the backlog through by restarting the plugin (stop flushes)
    await plugin.stop!();
    const files = await readdir(join(app.dataDir, "queue"));
    expect(files).toHaveLength(1);
    expect(await lines(files[0])).toHaveLength(2);

    server = await startFakeServer(port);
    await start();
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect((f.nmea as string[]).map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([VDM, VDM2]);
    expect(f.replay).toBe(true);
    await until(async () => (await readdir(join(app.dataDir, "queue"))).length === 0);
  });

  it("drains a pre-existing backlog before live sentences", async () => {
    await mkdir(join(app.dataDir, "queue"), { recursive: true });
    await writeFile(join(app.dataDir, "queue", "1.log"), `${VDM2}\n`);
    await start();
    app.emit("nmea0183", VDM);
    await until(() => server.frames.filter((f) => f.type === "publish").length === 2);
    const [first, second] = server.frames.filter((f) => f.type === "publish");
    expect((first.nmea as string[])[0]).toBe(VDM2);
    expect((second.nmea as string[])[0]).toContain(VDM);
  });

  it("keeps a file on disk when the socket drops mid-drain, without duplicating it", async () => {
    await mkdir(join(app.dataDir, "queue"), { recursive: true });
    await writeFile(join(app.dataDir, "queue", "1.log"), `${VDM2}\n`);
    server.ack = false;
    await start();
    await server.waitForFrame((f) => f.type === "publish" && f.replay === true);
    for (const c of server.clients) c.terminate();
    await until(() => server.clients.length === 0);
    await sleep(100);
    await plugin.stop!(); // flushes anything the drain wrongly copied into memory
    const files = await readdir(join(app.dataDir, "queue"));
    expect(files).toEqual(["1.log"]);
    expect(await lines("1.log")).toEqual([VDM2]);
  });

  it("re-encodes NMEA 2000 AIS PGNs as sentences tagged s:n2k", async () => {
    await start();
    app.emit("N2KAnalyzerOut", {
      pgn: 129038,
      fields: { userId: 244670316, longitude: 4.4, latitude: 52.1, sog: 5.1, cog: 1.2, heading: 1.3, navStatus: "Under way using engine", aisTransceiverInformation: "Channel A VDL reception" },
    });
    app.emit("N2KAnalyzerOut", { pgn: 129038, fields: { userId: 123456789, longitude: 4.4, latitude: 52.1, aisTransceiverInformation: "Own information not broadcast" } });
    // own MMSI while transmitting: the transponder stamps "VDL transmission", still own ship
    app.emit("N2KAnalyzerOut", { pgn: 129038, fields: { userId: 123456789, longitude: 4.4, latitude: 52.1, aisTransceiverInformation: "Channel A VDL transmission" } });
    app.emit("N2KAnalyzerOut", { pgn: 127250, fields: { heading: 1 } });
    const f = await server.waitForFrame((f) => f.type === "publish");
    const nmea = f.nmea as string[];
    expect(nmea).toHaveLength(3);
    expect(nmea[0]).toMatch(/^\\s:n2k,c:\d{13}\*[0-9A-F]{2}\\!AIVDM,1,1,,A,/);
    expect(nmea[1]).toMatch(/\\!AIVDO,1,1,,A,/);
    expect(nmea[2]).toMatch(/\\!AIVDO,1,1,,A,/);
    const { Parser } = await import("@signalk/nmea0183-signalk");
    const d = new Parser().parse(nmea[0].replace(/^\\[^\\]*\\/, ""));
    expect(d?.context).toBe("vessels.urn:mrn:imo:mmsi:244670316");
    const pos = d?.updates[0].values.find((v) => v.path === "navigation.position")?.value as { latitude: number; longitude: number };
    expect(pos.latitude).toBeCloseTo(52.1, 3);
    expect(pos.longitude).toBeCloseTo(4.4, 3);
  });

  it("never republishes a payload that came from aiscast", async () => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    app.emit("nmea0183", VDM); // e.g. signalk-n2kais-to-nmea0183 re-emitting our injected target
    app.emit("nmea0183", VDM2);
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect((f.nmea as string[]).map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([VDM2]);
  });
});

describe("recordings played back", () => {
  const OLD_RMC = "$GPRMC,163318.00,A,5310.81307,N,00525.70385,E,0.198,286.50,180612,,,A*64";
  const n2k = (timestamp: string) => ({
    pgn: 129038,
    timestamp,
    fields: { userId: 227006760, longitude: 4.4, latitude: 52.1 },
  });
  const published = () => server.frames.filter((f) => f.type === "publish").flatMap((f) => f.nmea as string[]);

  it("publishes NMEA 2000 and TAG-stamped traffic only while its time is current", async () => {
    await start();
    app.emit("N2KAnalyzerOut", n2k("2014-08-15T19:00:00.123Z"));
    app.emit("nmea0183", tagged(VDM2, Date.now() - 3600_000));
    app.emit("N2KAnalyzerOut", n2k(new Date().toISOString()));
    await server.waitForFrame((f) => f.type === "publish");
    await sleep(50);
    expect(published()).toHaveLength(1);
    expect(published()[0]).toContain("s:n2k");
    await until(() => app.status.some((s) => s.includes("not sharing old data, dated ")), 8000);
  });

  it("publishes nothing beside an old GPS date", async () => {
    await start();
    app.emit("nmea0183", OLD_RMC);
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", tagged(VDM2, Date.now())); // carries its own time, so it goes
    await server.waitForFrame((f) => f.type === "publish");
    await sleep(50);
    expect(published().map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([VDM2]);
  });

  it("remembers an old GPS date when the settings are saved", async () => {
    await start();
    app.emit("nmea0183", OLD_RMC);
    await plugin.stop();
    await until(() => server.clients.length === 0);
    plugin.start({ advanced: { server: server.url } }, () => {});
    await until(() => server.clients.length > 0);
    await sleep(100); // until it listens to the inputs
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", tagged(VDM2, Date.now()));
    await until(() => published().length > 0);
    await sleep(50);
    expect(published().map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([VDM2]);
  });

  it("shares nothing while the server plays its sample data, the position included", async () => {
    Object.assign(app, { config: { settings: { pipedProviders: [{ id: "n2k-sample-data", enabled: true }] } } });
    await start({ share: { position: true } });
    app.emit("nmea0183", VDM);
    app.emit("N2KAnalyzerOut", n2k(new Date().toISOString()));
    await until(() => app.status.some((s) => s.includes("playing sample data or a log")), 8000);
    expect(published()).toEqual([]);
  });

  it("stops sharing when a log is turned on while running, until the server restarts", async () => {
    const log = { id: "play", enabled: false, pipeElements: [{ type: "providers/multiplexedlog" }] };
    Object.assign(app, { config: { settings: { pipedProviders: [log] } } });
    await start();
    app.emit("nmea0183", VDM);
    await server.waitForFrame((f) => f.type === "publish");
    log.enabled = true;
    app.emit("nmea0183", VDM2);
    // Signal K goes on delivering what it had read from a log after the connection is turned off.
    log.enabled = false;
    app.emit("nmea0183", VDM2);
    await sleep(100);
    expect(published()).toHaveLength(1);
    await until(() => app.status.some((s) => s.includes("restart the server")), 8000);
    // Saving the settings stops and starts the same plugin object, and the server goes on delivering the log.
    await plugin.stop();
    await until(() => server.clients.length === 0); // or start() sees the old socket and returns early
    plugin.start({ advanced: { server: server.url } }, () => {});
    await until(() => server.clients.length > 0);
    app.emit("nmea0183", VDM2);
    await sleep(100);
    expect(published()).toHaveLength(1);
    // A server restart loads the plugin afresh.
    await plugin.stop();
    await until(() => server.clients.length === 0);
    await start();
    app.emit("nmea0183", STATIC);
    await until(() => published().length === 2);
    expect(published()[1]).toContain(STATIC);
  }, 30_000);
});

describe("other AIS networks over UDP", () => {
  const OWN = "!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*21"; // a transponder's own report, checksum intact
  const OWN_AS_VDM = "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23";
  let station: Socket;
  let port: number;
  let got: string[];

  beforeEach(async () => {
    got = [];
    station = createSocket("udp4");
    station.on("message", (m) => got.push(m.toString()));
    await new Promise<void>((done) => station.bind(0, "127.0.0.1", done));
    port = station.address().port;
  });

  afterEach(() => new Promise<void>((done) => station.close(() => done())));

  it("sends targets and own ship as plain received sentences, one per datagram", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", tagged(VDM2, Date.now()));
    app.emit("nmea0183", OWN);
    app.emit("nmea0183", "$GPRMC,123519,A,4807.038,N,01131.000,E,022.4,084.4,230394,003.1,W*6A");
    await until(() => got.length === 2);
    expect(got).toEqual([`${VDM2}\r\n`, `${OWN_AS_VDM}\r\n`]);
  });

  it("sends no old data", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", tagged(VDM2, Date.now() - 3600_000));
    app.emit("nmea0183", VDM);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM}\r\n`]);
  });

  it("follows the Share switches, each for its own part", async () => {
    await start({ share: { ownShip: false, udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", OWN);
    app.emit("nmea0183", VDM);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM}\r\n`]);
  });

  it("sends own ship alone when targets are not shared", async () => {
    await start({ share: { targets: false, udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", OWN);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${OWN_AS_VDM}\r\n`]);
  });

  it("leaves out a sentence with a bad checksum, which rewriting own ship would otherwise repair", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", VDO); // the fixture carries the VDM's checksum
    app.emit("nmea0183", VDM);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM}\r\n`]);
  });

  it("sends the self-reported position as a received class B report", async () => {
    await start({ share: { position: true, udp: [{ host: "127.0.0.1", port }] } });
    await until(() => got.length > 0);
    expect(got[0]).toMatch(/^!AIVDM,1,1,,[AB]?,B[^,]+,0\*[0-9A-F]{2}\r\n$/);
  });

  it("does not send again a sentence that a destination feeds back into the server", async () => {
    await start({ share: { position: true, udp: [{ host: "127.0.0.1", port }] } });
    await until(() => got.length > 0); // the self-reported position, as a received report
    const selfReport = got[0].trim();
    app.emit("nmea0183", VDM);
    await until(() => got.includes(`${VDM}\r\n`));
    const sent = got.length;
    app.emit("nmea0183", VDM); // both come back in on an input
    app.emit("nmea0183", selfReport);
    app.emit("nmea0183", VDM2);
    await until(() => got.includes(`${VDM2}\r\n`));
    await sleep(50);
    expect(got).toHaveLength(sent + 1);
    const published = server.frames.filter((f) => f.type === "publish").flatMap((f) => f.nmea as string[]);
    expect(published.filter((s) => s.endsWith(VDM))).toHaveLength(1);
  });

  it("marks self-reported and not-broadcast reports for the AISHub exception", async () => {
    const send = vi.spyOn(UdpOut.prototype, "send");
    try {
      await start({ share: { position: true, udp: [{ host: "127.0.0.1", port }] } });
      await until(() => send.mock.calls.length > 0);
      expect(send.mock.calls[0][1]).toBe(true); // built from GPS
      send.mockClear();
      app.emit("N2KAnalyzerOut", {
        pgn: 129039,
        fields: { userId: 123456789, longitude: 4.4, latitude: 52.1, aisTransceiverInformation: "Own information not broadcast" },
      });
      app.emit("nmea0183", VDM);
      expect(send.mock.calls.map((c) => c[1])).toEqual([true, false]);
    } finally {
      send.mockRestore();
    }
  });

  it("keeps a self-reported position from AISHub, by its host name or its address", async () => {
    const byAddress = new UdpOut([{ host: "127.0.0.1", port }], () => {}, { host: "127.0.0.1", address: "127.0.0.1" });
    byAddress.start();
    byAddress.send(VDM, true);
    byAddress.send(VDM2);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM2}\r\n`]);
    byAddress.stop();

    const sent: string[] = [];
    const byName = new UdpOut([{ host: "data.aishub.net", port: 2222 }], () => {}, { host: "192.0.2.1", address: "192.0.2.1" });
    (byName as unknown as { targets: { address: string }[] }).targets[0].address = "127.0.0.1";
    (byName as unknown as { socket: unknown }).socket = { send: (line: string) => sent.push(line) };
    byName.send(VDM, true);
    byName.send(VDM2);
    expect(sent).toEqual([`${VDM2}\r\n`]);
  });

  it("sends an NMEA 2000 own report that was not broadcast, as the transponder switch allows", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("N2KAnalyzerOut", {
      pgn: 129039,
      fields: { userId: 123456789, longitude: 4.4, latitude: 52.1, aisTransceiverInformation: "Own information not broadcast" },
    });
    await until(() => got.length === 1);
    expect(got[0]).toMatch(/^!AIVDM,1,1,,/);
  });

  it("splits an over-length NMEA 2000 class A static report into fragments", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("N2KAnalyzerOut", {
      pgn: 129794,
      fields: { userId: 227006760, name: "SELKIE", callsign: "FAB1234", destination: "BERGEN", length: 30, beam: 8 },
    });
    await until(() => got.length === 2);
    expect(got[0]).toMatch(/^!AIVDM,2,1,0,[AB]?,[^,]{60},0\*[0-9A-F]{2}\r\n$/);
    expect(got[1]).toMatch(/^!AIVDM,2,2,0,[AB]?,[^,]{1,60},\d\*[0-9A-F]{2}\r\n$/);
    expect(got.every((s) => s.length <= 82)).toBe(true);
    // The fragments are what went out, so they are what a destination feeding back would return.
    const published = () => server.frames.filter((f) => f.type === "publish").flatMap((f) => f.nmea as string[]);
    await until(() => published().length === 1);
    for (const s of got.splice(0)) app.emit("nmea0183", s.trim());
    app.emit("nmea0183", VDM);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM}\r\n`]);
    expect(published()).toHaveLength(2); // the report once, then VDM
  });

  it("ends each datagram with one line terminator, whatever the input carried", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", `${VDM}\r\n`);
    await until(() => got.length === 1);
    expect(got).toEqual([`${VDM}\r\n`]);
  });

  it("numbers its own fragments apart from a multi-sentence message passing through", async () => {
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    const first = TYPE5[0].replace(",2,1,3,", ",2,1,0,");
    const body = first.slice(1, first.indexOf("*"));
    let sum = 0;
    for (const c of body) sum ^= c.charCodeAt(0);
    app.emit("nmea0183", `!${body}*${sum.toString(16).toUpperCase().padStart(2, "0")}`);
    app.emit("N2KAnalyzerOut", { pgn: 129794, fields: { userId: 258857000, name: "SELKIE", callsign: "FAB1234", destination: "BERGEN", length: 30, beam: 8 } });
    await until(() => got.length === 3);
    expect(got[0]).toMatch(/^!AIVDM,2,1,0,/);
    expect(got[1]).toMatch(/^!AIVDM,2,1,1,/);
    expect(got[2]).toMatch(/^!AIVDM,2,2,1,/);
  });

  it("resolves a host name, and reaches every destination", async () => {
    await start({ share: { udp: [{ host: "localhost", port }, { host: "127.0.0.1", port }] } });
    await sleep(300); // nothing goes to a name until it resolves
    app.emit("nmea0183", VDM);
    await until(() => got.length >= 2);
    expect(got).toEqual([`${VDM}\r\n`, `${VDM}\r\n`]);
  });

  it("keeps sending when aiscast gives no token", async () => {
    server.keysStatus = 501;
    await start({ share: { udp: [{ host: "127.0.0.1", port }] } });
    app.emit("nmea0183", VDM);
    await until(() => got.length === 1);
  });

  it("never sends a payload that came from aiscast", async () => {
    await start({ receive: { mode: "always" }, share: { udp: [{ host: "127.0.0.1", port }] } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    app.emit("nmea0183", VDM);
    app.emit("nmea0183", VDM2);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM2}\r\n`]);
  });

  it("sends another vessel's static report whole when its last sentence matches one aiscast sent", async () => {
    await start({ receive: { mode: "always" }, share: { udp: [{ host: "127.0.0.1", port }] } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: TYPE5, mmsi: 227006760, msg_type: "ShipStaticData" });
    await until(() => app.deltas.length > 0);
    // A different vessel (another MMSI in the first sentence) with a short destination: the same padding.
    const body = TYPE5[0].slice(1, TYPE5[0].indexOf("*")).replace("53HOI:0", "53noH:0");
    let sum = 0;
    for (const c of body) sum ^= c.charCodeAt(0);
    const other = [`!${body}*${sum.toString(16).toUpperCase().padStart(2, "0")}`, TYPE5[1]];
    for (const s of other) app.emit("nmea0183", s);
    await until(() => got.length === 2);
    expect(got).toEqual(other.map((s) => `${s}\r\n`));
    const f = await server.waitForFrame((f) => f.type === "publish");
    expect((f.nmea as string[]).map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual(other);
    got = [];
    for (const s of TYPE5) app.emit("nmea0183", s); // aiscast's own report echoed back: neither sentence goes on
    app.emit("nmea0183", VDM2);
    await until(() => got.length > 0);
    await sleep(50);
    expect(got).toEqual([`${VDM2}\r\n`]);
  });

  it("lets the boat's receiver win once an echo of aiscast's copy would be long over", async () => {
    await start({ receive: { mode: "always" }, share: { udp: [{ host: "127.0.0.1", port }] } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const t0 = Date.now();
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(t0);
      server.send({ type: "event", time: new Date(t0).toISOString(), source: "kystverket", nmea: [STATIC], mmsi: 258857000, msg_type: "StaticDataReport" });
      await until(() => app.deltas.length > 0);
      app.emit("nmea0183", STATIC); // an echo, seconds after aiscast's copy
      vi.setSystemTime(t0 + 31_000);
      app.emit("nmea0183", STATIC); // the vessel's next, unchanged, static report on VHF
      await until(() => got.length > 0);
      await sleep(50);
      expect(got).toEqual([`${STATIC}\r\n`]);
      const f = await server.waitForFrame((f) => f.type === "publish");
      expect((f.nmea as string[]).map((s) => s.replace(/^\\[^\\]*\\/, ""))).toEqual([STATIC]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("still knows a static as aiscast's when the relay repeats it minutes after it arrived", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" }, share: { udp: [{ host: "127.0.0.1", port }] } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const position = () => ({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    const t0 = Date.now();
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(t0);
      server.send({ type: "event", time: new Date(t0).toISOString(), source: "kystverket", nmea: [STATIC], mmsi: 258857000, msg_type: "StaticDataReport" });
      server.send(position());
      await until(() => out.includes(STATIC));
      out.length = 0;
      vi.setSystemTime(t0 + 7 * 60_000); // long past the time a payload is remembered from its arrival
      server.send(position());
      await until(() => out.includes(STATIC)); // the cached static, repeated for plotters
      app.emit("nmea0183", STATIC); // a multiplexer echoing the relay back in
      app.emit("nmea0183", VDM);
      await until(() => got.length > 0);
      await sleep(50);
      expect(got).toEqual([`${VDM}\r\n`]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows the destinations in the status line", async () => {
    vi.useFakeTimers({ toFake: ["setInterval"] });
    try {
      await start({ receive: { mode: "off" }, share: { udp: [{ host: "127.0.0.1", port }] } });
      vi.advanceTimersByTime(5_000);
      expect(app.status.at(-1)).toMatch(/\(queue 0\)  UDP ×1  ↓ off  connected$/);
    } finally {
      vi.useRealTimers();
    }
  });

  it("leaves out destinations it cannot send to, and repeats", () => {
    const warned: string[] = [];
    const list = endpoints(
      [
        { host: " 5.9.207.224 ", port: 5321 },
        { host: "5.9.207.224", port: 5321 },
        { host: "Data.AISHub.net", port: 2222 },
        { host: "data.aishub.net", port: 2222 },
        { host: "::1", port: 5321 },
        { host: "data.aishub.net:2222", port: 2222 },
        { host: "", port: 5321 },
        { host: "data.aishub.net", port: 0 },
        { host: "data.aishub.net", port: 80.5 },
        { host: "two words", port: 1234 },
        { host: "data.aishub.net" },
        null,
      ],
      (m) => warned.push(m),
    );
    expect(list).toEqual([
      { host: "5.9.207.224", port: 5321 },
      { host: "data.aishub.net", port: 2222 },
    ]);
    expect(warned).toHaveLength(8);
    expect(endpoints(undefined, () => {})).toEqual([]);
    expect(endpoints("data.aishub.net", (m) => warned.push(m))).toEqual([]);
    expect(warned).toHaveLength(9);
  });
});

describe("buddy boats", () => {
  const buddylist = (urns: string[], enabled = true) =>
    writeFile(
      join(app.dataDir, "..", "signalk-buddylist-plugin.json"),
      JSON.stringify({ configuration: { buddies: urns.map((urn) => ({ urn })) }, enabled }),
    );

  it("follows buddies from the buddylist plugin, and keeps them when local AIS silences the radius", async () => {
    await buddylist(["urn:mrn:imo:mmsi:258857000", "urn:mrn:imo:mmsi:227006760"]);
    await start();
    const sub = await server.waitForFrame((f) => f.type === "subscribe" && f.mmsi != null && f.bbox != null);
    expect(sub.mmsi).toEqual([227006760, 258857000]);
    app.emit("nmea0183", VDM); // auto mode drops the box but keeps the buddies
    const only = await server.waitForFrame((f) => f.type === "subscribe" && f.bbox == null);
    expect(only.mmsi).toEqual([227006760, 258857000]);
    expect(server.frames.find((f) => f.type === "unsubscribe")).toBeUndefined();
  });

  it("follows buddies and injects them even with receive off", async () => {
    await buddylist(["urn:mrn:imo:mmsi:258857000"]);
    await start({ receive: { mode: "off" } });
    const sub = await server.waitForFrame((f) => f.type === "subscribe");
    expect(sub).toEqual({ type: "subscribe", snapshot: true, own: false, mmsi: [258857000] });
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    expect(app.deltas[0].context).toBe("vessels.urn:mrn:imo:mmsi:258857000");
  });

  it("trims the list to the welcome frame's mmsi cap instead of losing the whole subscription", async () => {
    await buddylist(["urn:mrn:imo:mmsi:258857000", "urn:mrn:imo:mmsi:227006760"]);
    await start({ receive: { mode: "off" } });
    await server.waitForFrame((f) => f.type === "subscribe" && (f.mmsi as number[]).length === 2);
    server.send({ type: "welcome", limits: { mmsis: 1 } });
    const trimmed = await server.waitForFrame((f) => f.type === "subscribe" && (f.mmsi as number[]).length === 1);
    expect(trimmed.mmsi).toEqual([227006760]);
  });

  it("ignores itself, malformed URNs, and a disabled buddylist plugin", async () => {
    await buddylist(["urn:mrn:imo:mmsi:123456789", "urn:mrn:imo:mmsi:12345", "bogus"]);
    await start({ receive: { mode: "off" } });
    await sleep(100);
    expect(server.frames.find((f) => f.type === "subscribe")).toBeUndefined();
  });
});

describe("config UI", () => {
  it("disables the GPS position option without an MMSI and says why", () => {
    type Ui = { share: { position: Record<string, unknown> } };
    const ui = (createPlugin(app).uiSchema as () => Ui)();
    expect(ui.share.position["ui:disabled"]).toBeUndefined();
    const bare = fakeApp({ mmsi: undefined });
    const noMmsi = (createPlugin(bare).uiSchema as () => Ui)();
    expect(noMmsi.share.position["ui:disabled"]).toBe(true);
    expect(noMmsi.share.position["ui:help"]).toMatch(/MMSI/);
  });

  it("links the boat's station page on openwaters.io, and only for the default server", async () => {
    expect(stationPageHelp("https://ais.openwaters.io", "ed25519:abc")).toBe(
      "This boat's station page: https://openwaters.io/ais/stations/station:ed25519:abc",
    );
    expect(stationPageHelp("https://ais.openwaters.io", null)).toBeNull();
    expect(stationPageHelp(server.url, "ed25519:abc")).toBeNull();
    type Ui = { advanced: { token: Record<string, unknown> } };
    await start(); // the fake server is not the default, so no link
    expect((plugin.uiSchema as () => Ui)().advanced.token["ui:help"]).toBeUndefined();
  });
});

describe("configured token", () => {
  it("says how to go back to the plugin's own token when aiscast refuses a pasted one", async () => {
    await start({ advanced: { server: server.url, token: "ak1.pasted.token" } });
    server.send({ type: "error", error: "token not valid from this address" });
    await until(() => app.errors.length > 0);
    expect(app.errors[0]).toMatch(/refused the configured token: token not valid from this address\. Clear Advanced → Access token/);
    expect(server.keyRequests).toHaveLength(0);
  });
});

describe("user agent", () => {
  it("names the plugin and its version on the token request and the stream connection", async () => {
    await start();
    expect(server.agents).toHaveLength(2);
    for (const agent of server.agents) expect(agent).toMatch(/^signalk-aiscast\/\d+\.\d+\.\d+$/);
  });
});

describe("refusals", () => {
  it("mints a new token and reconnects with it when aiscast refuses the plugin's own", async () => {
    await start();
    expect(server.auth).toEqual(["Bearer ak1.test.token"]);
    server.token = "ak1.fresh.token";
    // What aiscast does with a token it no longer takes: an error frame, then a policy close.
    server.send({ type: "error", error: "token revoked" });
    server.clients[0].close(1008, "token revoked");
    await until(() => server.auth.at(-1) === "Bearer ak1.fresh.token");
    expect(app.errors[0]).toBe("aiscast refused the token: token revoked");
    expect(server.keyRequests).toHaveLength(2);
  });

  it("stops sharing when aiscast refuses publishing, and says so", async () => {
    await start();
    server.send({ type: "error", error: "publish not allowed for this token" });
    await until(() => app.errors.length > 0);
    expect(app.errors[0]).toBe("aiscast refused publishing: publish not allowed for this token");
    app.emit("nmea0183", VDM);
    await sleep(100);
    expect(server.frames.filter((f) => f.type === "publish")).toHaveLength(0);
  });

  it("says which limit a refused subscription ran into", async () => {
    await start({ receive: { mode: "always" } });
    server.send({ type: "error", error: "bbox too large" });
    server.send({ type: "error", error: "too many mmsi" });
    await until(() => app.errors.length === 2);
    expect(app.errors).toEqual([
      "aiscast refused the subscription: bbox too large (reduce the radius)",
      "aiscast refused the buddy list: too many mmsi (trim the buddy list)",
    ]);
  });
});

describe("status line", () => {
  it("shows the key, sending rate, queue, receive state, and connection, and why aiscast refused it", async () => {
    vi.useFakeTimers({ toFake: ["setInterval"] });
    try {
      await start({ receive: { mode: "off" } });
      vi.advanceTimersByTime(5_000);
      expect(app.status.at(-1)).toMatch(/^key \S{8}…  ↑ 0\/min \(queue 0\)  ↓ off  connected$/);
      server.clients[0].close(1008, "station blocked");
      await until(() => server.clients.length === 0);
      await sleep(50); // the plugin's side of the close
      vi.advanceTimersByTime(5_000);
      expect(app.status.at(-1)).toMatch(/  refused: station blocked$/);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("downlink", () => {
  it("auto mode subscribes around the vessel while no AIS is heard locally, and unsubscribes when it is", async () => {
    await start();
    const sub = await server.waitForFrame((f) => f.type === "subscribe");
    const [minLat, minLon, maxLat, maxLon] = (sub.bbox as number[][])[0];
    expect(minLat).toBeLessThan(59.9);
    expect(maxLat).toBeGreaterThan(59.9);
    expect(minLon).toBeLessThan(10.7);
    expect(maxLon).toBeGreaterThan(10.7);
    app.emit("nmea0183", VDM);
    await server.waitForFrame((f) => f.type === "unsubscribe");
  });

  it("does not subscribe without a position", async () => {
    delete app.self["navigation.position"];
    await start({ receive: { mode: "always" } });
    await sleep(100);
    expect(server.frames.find((f) => f.type === "subscribe")).toBeUndefined();
  });

  it("injects events through the server parser with its own $source and the event time, dropping self", async () => {
    await start({ receive: { mode: "always" } });
    const sub = await server.waitForFrame((f) => f.type === "subscribe");
    expect(sub.own).toBe(false); // aiscast leaves out our own publishes
    const time = new Date().toISOString();
    server.send({ type: "event", time, source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", time, source: "kystverket", nmea: [VDM2], mmsi: 123456789, msg_type: "PositionReport", lat: 1, lon: 1 }); // self MMSI
    await until(() => app.deltas.length >= 1);
    await sleep(50);
    expect(app.deltas).toHaveLength(1);
    const d = app.deltas[0];
    expect(d.context).toBe("vessels.urn:mrn:imo:mmsi:227006760");
    expect(d.updates[0].$source).toBe("signalk-aiscast.net.feed-a3lzdHZlcmtldA");
    expect(d.updates[0].timestamp).toBe(time);
    expect((d.updates[0] as { source?: unknown }).source).toBeUndefined();
    const paths = d.updates.flatMap((u) => ("values" in u ? u.values.map((v) => v.path) : []));
    expect(paths).toContain("navigation.position");
  });

  it("clears a target's speed, course, and heading when it reports them as not available", async () => {
    const model = new FullSignalK(app.selfId);
    app.handleMessage = (_id, delta) => {
      app.deltas.push(delta as Delta);
      model.addDelta(delta);
    };
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const event = { type: "event", time: new Date().toISOString(), source: "kystverket", mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 };
    server.send({ ...event, nmea: ["!AIVDM,1,1,,A,13HOI:0P1T04Tv00TWh3Q2mp0000,0*55"] }); // 10 kn, course and heading 90°
    await until(() => app.deltas.length === 1);
    const { navigation } = model.retrieve().vessels["urn:mrn:imo:mmsi:227006760"];
    expect(navigation.speedOverGround.value).toBeCloseTo(5.144, 3);
    expect(navigation.courseOverGroundTrue.value).toBeCloseTo(Math.PI / 2, 5);
    expect(navigation.headingTrue.value).toBeCloseTo(Math.PI / 2, 5);

    server.send({ ...event, nmea: ["!AIVDM,1,1,,A,13HOI:0P?w04Tv00TWh>4?wp0000,0*07"] }); // the same position, all three not available
    await until(() => app.deltas.length === 2);
    expect(navigation.speedOverGround.value).toBeNull();
    expect(navigation.courseOverGroundTrue.value).toBeNull();
    expect(navigation.headingTrue.value).toBeNull();
    expect(navigation.position.value).toEqual({ latitude: 1, longitude: 1 });
  });

  it("keeps each feed's credits readable by the source of a value, without treating network updates as VHF", async () => {
    const model = new FullSignalK(app.selfId);
    app.handleMessage = (_id, delta) => {
      app.deltas.push(delta as Delta);
      model.addDelta(delta);
    };
    app.getPath = (path) => path.split(".").reduce((node, key) => node?.[key], model.retrieve());
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const position = { type: "event", time: new Date().toISOString(), nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 };
    const government = { source: "kystverket", license: "NLOD-2.0", attribution: "Credit the Norwegian Coastal Administration." };
    const aggregate = { source: "aishub", license: "AISHub", attribution: "Credit AISHub contributors." };
    server.send({ ...position, ...government });
    await until(() => app.deltas.length === 1);
    const vessel = model.retrieve().vessels["urn:mrn:imo:mmsi:227006760"];
    const governmentSource = vessel.navigation.position.$source;
    expect(vessel.sensors.aiscast.value).toEqual(government);
    expect(vessel.sensors.aiscast.$source).toBe(governmentSource);

    server.send({ ...position, ...aggregate });
    await until(() => app.deltas.length === 2);
    const aggregateSource = vessel.navigation.position.$source;
    expect(aggregateSource).not.toBe(governmentSource);
    expect(vessel.sensors.aiscast.values[governmentSource].value).toEqual(government);
    expect(vessel.sensors.aiscast.values[aggregateSource].value).toEqual(aggregate);

    server.send({ type: "event", time: new Date(Date.now() - 30 * 60_000).toISOString(), ...aggregate, nmea: TYPE5, mmsi: 227006760, msg_type: "ShipStaticData" });
    await until(() => app.deltas.length === 3);
    expect(vessel.name).toBe("TEST VESSEL");
    expect(vessel.communication.callsignVhf).toBe("FQ1234");
    expect(vessel.sensors.aiscast.values[governmentSource].value).toEqual(government);
    expect(vessel.sensors.aiscast.values[aggregateSource].value).toEqual(aggregate);

    server.send({ ...position, source: "aishub" });
    await until(() => app.deltas.length === 4);
    expect(vessel.sensors.aiscast.value).toEqual({ source: "aishub" });

    for (let i = 0; i < 32; i++) {
      server.send({ ...position, source: `station:ed25519:receiver-${i}/n2k`, license: "CC0-1.0", attribution: "Open Waters AIS" });
    }
    await until(() => app.deltas.length === 36);
    expect(Object.keys(vessel.navigation.position.values)).toHaveLength(3);
    expect(Object.keys(vessel.sensors.aiscast.values)).toHaveLength(3);
    expect(vessel.sensors.aiscast.value.source).toBe("station:ed25519:receiver-31/n2k");
  });

  it.each(["signalk-aiscast.net", "signalk-aiscast.net.feed-a3lzdHZlcmtldA"])("does not treat network source %s as a fresh VHF receiver", async (source) => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    app.model["vessels.urn:mrn:imo:mmsi:227006760.navigation.position"] = {
      $source: source,
      timestamp: new Date().toISOString(),
    };
    server.send({ type: "event", time: new Date().toISOString(), source: "aishub", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
  });

  it("keeps station source ids safe for Signal K paths and credits multipart static updates", async () => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const time = new Date(Date.now() - 30 * 60_000).toISOString();
    const source = "station:ed25519:key.with/slashes";
    server.send({ type: "event", time, source, license: "ODbL-1.0", attribution: "Open Waters AIS", nmea: TYPE5, mmsi: 227006760, msg_type: "ShipStaticData" });
    await until(() => app.deltas.length === 1);
    const updates = app.deltas[0].updates;
    expect(updates.every((u) => u.$source === updates[0].$source && u.timestamp === time)).toBe(true);
    expect(updates[0].$source).toMatch(/^signalk-aiscast\.net\.feed-[A-Za-z0-9_-]+$/);
    const values = updates.flatMap((u) => "values" in u ? u.values : []);
    expect(values.find((v) => v.path === "sensors.aiscast")?.value).toEqual({ source, license: "ODbL-1.0", attribution: "Open Waters AIS" });
    expect(values).toContainEqual({ path: "", value: { name: "TEST VESSEL" } });
  });

  it.each([
    ["station:one", "station:two/n2k", "signalk-aiscast.net.feed-c3RhdGlvbg"],
    ["udp:one", "udp:two", "signalk-aiscast.net.feed-dWRw"],
    ["mmsi:227006760", "mmsi:258857000", "signalk-aiscast.net.feed-bW1zaQ"],
    ["http:one", "http:two", "signalk-aiscast.net.feed-aHR0cA"],
    ["v1:one", "v1:two", "signalk-aiscast.net.feed-djE"],
    [undefined, "", "signalk-aiscast.net"],
  ])("groups %s and %s under one source", async (first, second, expected) => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    for (const source of [first, second]) {
      server.send({ type: "event", time: new Date().toISOString(), source, nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    }
    await until(() => app.deltas.length === 2);
    expect(app.deltas.map((d) => d.updates[0].$source)).toEqual([expected, expected]);
  });

  it("treats a similar source name outside the network namespace as local VHF", async () => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    app.model["vessels.urn:mrn:imo:mmsi:227006760.navigation.position"] = {
      $source: "signalk-aiscast.network",
      timestamp: new Date().toISOString(),
    };
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    expect(app.deltas[0].context).toBe("vessels.urn:mrn:imo:mmsi:258857000");
  });

  it("in always mode leaves a target alone that the local receiver updated recently", async () => {
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    app.model["vessels.urn:mrn:imo:mmsi:227006760.navigation.position"] = {
      $source: "ais-receiver.AI",
      timestamp: new Date().toISOString(),
    };
    const time = new Date().toISOString();
    server.send({ type: "event", time, source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", time, source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    expect(app.deltas[0].context).toBe("vessels.urn:mrn:imo:mmsi:258857000");
  });

  it("relays injected targets on nmea0183out, but not ones the local receiver already covers", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    app.model["vessels.urn:mrn:imo:mmsi:227006760.navigation.position"] = {
      $source: "ais-receiver.AI",
      timestamp: new Date().toISOString(),
    };
    const now = new Date().toISOString();
    server.send({ type: "event", time: now, source: "kystverket", nmea: [`\\c:1755703554342*4B\\${VDM}`], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", time: now, source: "kystverket", nmea: [`\\c:1755703554342*4B\\${VDM2}`], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    await sleep(50);
    expect(out).toEqual([VDM2]); // TAG block stripped, VHF-fresh target not relayed
  });

  it("drops stale, missing-time, and future position events before injection", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const stale = new Date(Date.now() - 5 * 60_000).toISOString();
    const future = new Date(Date.now() + 60_000).toISOString();
    server.send({ type: "event", time: stale, source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    server.send({ type: "event", time: future, source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    await sleep(50);
    expect(app.deltas).toEqual([]);
    expect(out).toEqual([]);
  });

  it("holds snapshot statics until a live position, then repeats each one 6 minutes after it last went out", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const position = () => ({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });
    const statik = (nmea: string, time?: string) => ({ type: "event", time, source: "kystverket", nmea: [nmea], mmsi: 258857000, msg_type: "StaticDataReport" });
    const expectOut = async (expected: string[]) => {
      await until(() => out.length >= expected.length);
      await sleep(50);
      expect(out.splice(0)).toEqual(expected);
    };

    const t0 = Date.now();
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(t0);
      const stale = new Date(t0 - 5 * 60_000).toISOString();
      server.send(statik(STATIC, stale));
      server.send(statik(STATIC_B, stale));
      await until(() => app.deltas.length === 2);
      await sleep(50);
      expect(out).toEqual([]); // snapshot statics injected, not relayed

      server.send(position());
      await expectOut([VDM2, STATIC, STATIC_B]); // both type 24 parts follow the first live position

      vi.setSystemTime(t0 + 5 * 60_000);
      server.send(position());
      await expectOut([VDM2]); // nothing due yet
      server.send(statik(STATIC, new Date().toISOString()));
      await expectOut([STATIC]); // a live static goes straight out and restarts its own clock

      vi.setSystemTime(t0 + 6 * 60_000);
      server.send(position());
      await expectOut([VDM2, STATIC_B]); // part A went out a minute ago, so only part B is due

      vi.setSystemTime(t0 + 11 * 60_000);
      server.send(position());
      await expectOut([VDM2, STATIC]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("holds a replayed static that follows a live snapshot position until the next position", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    const position = () => ({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM2], mmsi: 258857000, msg_type: "PositionReport", lat: 1, lon: 1 });

    // The server's snapshot order: last position, then last static.
    server.send(position());
    server.send({ type: "event", time: new Date(Date.now() - 30 * 60_000).toISOString(), source: "kystverket", nmea: [STATIC], mmsi: 258857000, msg_type: "StaticDataReport" });
    await until(() => app.deltas.length === 2);
    await sleep(50);
    expect(out).toEqual([VDM2]);

    server.send(position());
    await until(() => out.length === 3);
    expect(out).toEqual([VDM2, VDM2, STATIC]);
  });

  it("relays a class A's two-sentence type 5 after its first live position", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date(Date.now() - 5 * 60_000).toISOString(), source: "kystverket", nmea: TYPE5, mmsi: 227006760, msg_type: "ShipStaticData" });
    await until(() => app.deltas.length === 1);
    await sleep(50);
    expect(out).toEqual([]);

    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => out.length === 3);
    expect(out).toEqual([VDM, ...TYPE5]);
  });

  it("converts relayed remote VDO sentences to VDM", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always" } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: ["!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*21"], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    expect(out).toEqual([VDM]);
  });

  it("does not relay on nmea0183out when the setting is off", async () => {
    const out: string[] = [];
    app.on("nmea0183out", (s: string) => out.push(s));
    await start({ receive: { mode: "always", nmea0183out: false } });
    await server.waitForFrame((f) => f.type === "subscribe");
    server.send({ type: "event", time: new Date().toISOString(), source: "kystverket", nmea: [VDM], mmsi: 227006760, msg_type: "PositionReport", lat: 1, lon: 1 });
    await until(() => app.deltas.length === 1);
    await sleep(50);
    expect(out).toEqual([]);
  });
});
