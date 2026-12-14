// NMEA 2000 AIS PGNs → !AIVDM/!AIVDO. N2K carries the decoded fields, not the VHF bits, so this is a re-encode;
// aiscast sees these with TAG `s:n2k`. Adapted from signalk-n2kais-to-nmea0183 (Apache-2.0, Scott Bender):
// https://github.com/SignalK/signalk-n2kais-to-nmea0183
import type { ServerAPI } from "@signalk/server-api";
import {
  AisAssignedModeValues,
  AisTransceiver,
  AtonTypeValues,
  convertNamesToCamel,
  NavStatusValues,
  PositionAccuracy,
  RaimFlag,
  ShipTypeValues,
  YesNo,
} from "@canboat/ts-pgns";
import ggencoder from "ggencoder";
import { deg } from "./ownship.js";

const { AisEncode } = ggencoder; // CommonJS without static named exports

export const AIS_PGNS = new Set([129038, 129039, 129041, 129794, 129809, 129810]);
// AIS "not available" for fields ggencoder would otherwise encode as 0: under way using engine, not turning.
const NAVSTATUS_NA = 15;
const ROT_NA = -128;

interface Fields {
  [k: string]: unknown;
}

export interface N2kReport {
  sentence: string;
  notBroadcast: boolean; // own ship from a transponder in silent or receive-only mode: nothing went out on VHF
}

// One canboatjs message (app.on('N2KAnalyzerOut')) → one sentence, or null when it is not an AIS PGN we encode.
export function n2kToSentence(app: ServerAPI, msg: { pgn: number; fields?: Fields }): string | null {
  return n2kToReport(app, msg)?.sentence ?? null;
}

export function n2kToReport(app: ServerAPI, msg: { pgn: number; fields?: Fields }): N2kReport | null {
  if (!AIS_PGNS.has(msg.pgn)) return null;
  const pgn = convertNamesToCamel(app, msg as never) as { fields: Fields };
  const f = pgn.fields ?? {};
  // A transmitting transponder stamps its own position "Channel A/B VDL transmission", not
  // "Own information not broadcast" (that's silent/receive-only mode), so match by MMSI too.
  const notBroadcast = f.aisTransceiverInformation === AisTransceiver.OwnInformationNotBroadcast;
  const own = notBroadcast || (f.userId !== undefined && f.userId === Number(app.getSelfPath("mmsi")));
  let enc: Record<string, unknown> | null = null;
  switch (msg.pgn) {
    case 129038: // class A position
      enc = {
        aistype: 3,
        mmsi: f.userId,
        navstatus: (f.navStatus !== undefined ? NavStatusValues[f.navStatus as string] : undefined) ?? NAVSTATUS_NA,
        sog: mpsToKn(f.sog as number | undefined),
        lon: f.longitude,
        lat: f.latitude,
        cog: course(f.cog as number | undefined),
        hdg: heading(f.heading as number | undefined),
        rot: rotToAis(f.rateOfTurn as number | undefined),
      };
      break;
    case 129039: // class B position
      enc = {
        aistype: 18,
        mmsi: f.userId,
        sog: mpsToKn(f.sog as number | undefined),
        accuracy: f.positionAccuracy === PositionAccuracy.Low ? 0 : 1,
        lon: f.longitude,
        lat: f.latitude,
        cog: course(f.cog as number | undefined),
        hdg: heading(f.heading as number | undefined),
      };
      break;
    case 129794: // class A static and voyage
      enc = {
        aistype: 5,
        mmsi: f.userId,
        imo: f.imoNumber,
        cargo: f.typeOfShip !== undefined ? ShipTypeValues[f.typeOfShip as string] : undefined,
        callsign: f.callsign,
        shipname: f.name,
        destination: f.destination,
        draught: f.draft,
        ...dimensions(f.positionReferenceFromBow, f.length, f.positionReferenceFromStarboard, f.beam),
      };
      break;
    case 129809: // class B static, part A
      enc = { aistype: 24, part: 0, mmsi: f.userId, shipname: f.name };
      break;
    case 129810: // class B static, part B
      enc = {
        aistype: 24,
        part: 1,
        mmsi: f.userId,
        cargo: f.typeOfShip !== undefined ? ShipTypeValues[f.typeOfShip as string] : undefined,
        callsign: f.callsign,
        ...dimensions(f.positionReferenceFromBow, f.length, f.positionReferenceFromStarboard, f.beam),
      };
      break;
    case 129041: // aid to navigation
      enc = {
        aistype: 21,
        mmsi: f.userId,
        aid_type: f.atonType !== undefined ? AtonTypeValues[f.atonType as string] : undefined,
        atonname: f.atonName,
        accuracy: f.positionAccuracy === PositionAccuracy.Low ? 0 : 1,
        lon: f.longitude,
        lat: f.latitude,
        off_position: f.offPositionIndicator === YesNo.Yes ? 1 : 0,
        raim: f.raim === RaimFlag.InUse ? 1 : 0,
        virtual_aid: f.virtualAtonFlag === YesNo.Yes ? 1 : 0,
        assigned: f.assignedModeFlag !== undefined ? AisAssignedModeValues[f.assignedModeFlag as string] : undefined,
        ...dimensions(f.positionReferenceFromTrueNorthFacingEdge, f.lengthDiameter, f.positionReferenceFromStarboardEdge, f.beamDiameter),
      };
      break;
  }
  if (!enc || typeof enc.mmsi !== "number" || enc.mmsi === 0) return null;
  const out = new AisEncode({ repeat: 0, own, ...enc });
  return out.valid ? { sentence: out.nmea, notBroadcast } : null;
}

function dimensions(fromBow: unknown, length: unknown, fromStarboard: unknown, beam: unknown): Record<string, number> {
  const d: Record<string, number> = {};
  if (typeof fromBow === "number") d.dimA = fromBow;
  if (typeof fromBow === "number" && typeof length === "number") d.dimB = length - fromBow;
  if (typeof beam === "number" && typeof fromStarboard === "number") d.dimC = beam - fromStarboard;
  if (typeof fromStarboard === "number") d.dimD = fromStarboard;
  return d;
}

// ggencoder truncates what it is given, so each value arrives rounded to the step AIS carries. Near north
// that wraps to 0 rather than rounding up to 360, which AIS reads as not available.
function course(rad: number | undefined): number | undefined {
  return rad === undefined ? undefined : (Math.round(deg(rad) * 10) % 3600) / 10;
}

function heading(rad: number | undefined): number | undefined {
  return rad === undefined ? undefined : Math.round(deg(rad)) % 360;
}

function mpsToKn(mps: number | undefined): number | undefined {
  return mps === undefined ? undefined : mps * 1.9438444924574;
}

// AIS rate of turn: 4.733 * sqrt(deg/min), sign preserved; 0 stays "not turning". A measured rate tops out
// at ±126, which means 708°/min or faster; ±127 is reserved for a turn with no rate-of-turn sensor behind it
// (ITU-R M.1371, Table 46).
function rotToAis(radPerSec: number | undefined): number {
  if (radPerSec === undefined) return ROT_NA;
  const degPerMin = Math.abs(radPerSec) * 3437.74677078493;
  return Math.sign(radPerSec) * Math.min(126, Math.round(4.733 * Math.sqrt(degPerMin)));
}
