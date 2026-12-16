import { createSocket } from "node:dgram";
import { e2eAuth } from "./auth";
import { e2ePorts } from "./ports";

/** The e2e server, from e2e/server.sh, and the port it hears volunteer receivers on. */
export const API = `http://127.0.0.1:${e2ePorts().api}`;
const UDP_PORT = e2ePorts().udp;

/**
 * The Gulf of Finland between Helsinki and Tallinn, the busiest water Digitraffic reports on,
 * as minLat,minLon,maxLat,maxLon. The map opens over it at MAP_HASH.
 */
export const AREA = "59.3,22.8,60.5,27.0";
export const MAP_HASH = "#map=8/59.85/24.9";

export interface VesselRef {
  mmsi: number;
  name: string;
}

export async function api<T>(path: string): Promise<T> {
  const res = await fetch(`${API}${path}`, { headers: { Authorization: `Bearer ${e2eAuth().token}` } });
  if (!res.ok) throw new Error(`${path}: ${res.status} ${await res.text()}`);
  return res.json() as Promise<T>;
}

/**
 * Vessels heard in AREA that have sent their name. Ships only: gear, such as the buoy heardGear
 * sends, has no name in its address, and tests build a vessel's address from its name.
 */
export async function namedVessels(): Promise<VesselRef[]> {
  const fc = await api<{ features: Array<{ properties: { mmsi: number; name?: string } }> }>(`/v1/vessels?bbox=${AREA}&kind=vessel`);
  return fc.features.flatMap((f) => (f.properties.name ? [{ mmsi: f.properties.mmsi, name: f.properties.name }] : []));
}

/** One of them. The global setup waits until there are some. */
export async function namedVessel(): Promise<VesselRef> {
  const [vessel] = await namedVessels();
  if (!vessel) throw new Error("no named vessel in the test area");
  return vessel;
}

/** Coho's identity with a synthetic position, heard only by this run's local UDP server. */
export async function heardFerry(): Promise<VesselRef> {
  const mmsi = 366929710;
  const sentences = [
    "!AIVDM,1,1,,A,15MsW;U000G:voPKR=@00?v00000,0*3C",
    "!AIVDM,2,1,7,A,55MsW;P1=MuD0000000<tPt0000000000000000t6@j::000000000000000,0*64",
    "!AIVDM,2,2,7,A,00000000000,2*23",
  ];
  const socket = createSocket("udp4");
  await new Promise<void>((resolve, reject) =>
    socket.send(sentences.join("\n") + "\n", UDP_PORT, "127.0.0.1", (err) => (err ? reject(err) : resolve())),
  );
  socket.close();
  for (let i = 0; i < 50; i++) {
    const vessel = await api<{ properties: { name?: string; imo?: number } }>(`/v1/vessels/${mmsi}`).catch(() => undefined);
    if (vessel?.properties.name === "COHO" && vessel.properties.imo === 5076949) return { mmsi, name: "COHO" };
    await new Promise((done) => setTimeout(done, 100));
  }
  throw new Error("the local e2e server never held Coho's ferry identity");
}

/**
 * An inland vessel under a Dutch MMSI, as a volunteer receiver hears one: the ship's
 * position report and its inland static report, which carries its ENI. Search lists only vessels with a
 * position. Sends them over UDP and waits until the e2e server serves the ENI.
 */
export async function heardInlandVessel(): Promise<{ mmsi: number; eni: string }> {
  const mmsi = 244650946;
  const eni = "02103547";
  const sentences = ["!AIVDM,1,1,,A,13aDChPP000FKS0Md``00?wp0000,0*65", "!AIVDM,1,1,,B,83aDChPj2d<dL<uM=hhhI?a@6HP0,0*40"];
  const socket = createSocket("udp4");
  await new Promise<void>((resolve, reject) =>
    socket.send(`${sentences.join("\n")}\n`, UDP_PORT, "127.0.0.1", (err) => (err ? reject(err) : resolve())),
  );
  socket.close();
  for (let i = 0; i < 50; i++) {
    const vessel = await api<{ properties: { eni?: string } }>(`/v1/vessels/${mmsi}`).catch(() => undefined);
    if (vessel?.properties.eni === eni) return { mmsi, eni };
    await new Promise((done) => setTimeout(done, 100));
  }
  throw new Error("the e2e server never served the inland vessel's ENI");
}

/**
 * A fishing-net buoy under an aid's 99 MMSI, as a volunteer receiver hears one: a vessel's
 * position report with the course of its drift and the out-of-range heading HSD-NET units send
 * (456), its name, a serial and its battery level, and the 10 m square it reports as its size. Sends it over UDP and waits until the e2e server holds it as gear.
 */
export async function heardGear(): Promise<VesselRef> {
  const mmsi = 994123456;
  const sentences = [
    "!AIVDM,1,1,,A,1>l4Nh?P011ivs0RCKl9UN@00000,0*30",
    "!AIVDM,1,1,,A,H>l4Nh0pEB09DuV3NoOFD000000,2*5A",
    "!AIVDM,1,1,,A,H>l4Nh40000000000000000`5550,0*7F",
  ];
  const socket = createSocket("udp4");
  await new Promise<void>((resolve, reject) =>
    socket.send(sentences.join("\n") + "\n", UDP_PORT, "127.0.0.1", (err) => (err ? reject(err) : resolve())),
  );
  socket.close();
  for (let i = 0; i < 50; i++) {
    const res = await fetch(`${API}/v1/vessels/${mmsi}`, { headers: { Authorization: `Bearer ${e2eAuth().token}` } });
    if (res.ok) {
      // The server serves no size for gear, so the name, sent beside it, says the static reports are in.
      const { properties } = (await res.json()) as { properties: { kind: string; name?: string } };
      if (properties.kind === "gear" && properties.name) return { mmsi, name: properties.name };
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("the e2e server never held the buoy as gear");
}

// Two position reports from gpsd's sample log, of ships Digitraffic will not also be reporting.
const VOLUNTEER_HEARS = ["!AIVDM,1,1,,A,15RTgt0PAso;90TKcjM8h6g208CQ,0*4A", "!AIVDM,1,1,,A,16SteH0P00Jt63hHaa6SagvJ087r,0*42"];

/**
 * Plays a volunteer receiver: sends the e2e server what one heard, over UDP as a forwarder does, and
 * waits until the station list has it. Digitraffic is a feed, which the station list leaves out.
 * Returns the station's id.
 */
export async function heardFromVolunteer(): Promise<string> {
  const socket = createSocket("udp4");
  await new Promise<void>((resolve, reject) =>
    socket.send(VOLUNTEER_HEARS.join("\n") + "\n", UDP_PORT, "127.0.0.1", (err) => (err ? reject(err) : resolve())),
  );
  socket.close();
  for (let i = 0; i < 50; i++) {
    const stations = await api<Array<{ station: string; source: string; last_age_s: number }>>("/v1/stations");
    // An earlier test in this run may have listed the station already, before these lines arrive.
    const volunteer = stations.find((s) => s.source.startsWith("udp:") && s.last_age_s < 10);
    if (volunteer) return volunteer.station;
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("the e2e server never listed the volunteer station");
}
