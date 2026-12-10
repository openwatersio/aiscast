import { describe, expect, it } from "vitest";
import { asVDM, fragments, isAis, isOwnShip, payloadKey, stripTag, tagged, validChecksum, xorChecksum } from "../src/nmea.js";
import { bbox, distanceNm } from "../src/downlink.js";

const VDM = "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23";
const TAGGED = "\\s:2573010,c:1787234980*03\\!BSVDM,1,1,,B,13noH:00000H@P@RSPEakGK@0D33,0*43";

describe("nmea helpers", () => {
  it("recognises AIS sentences from any talker, with or without TAG block", () => {
    expect(isAis(VDM)).toBe(true);
    expect(isAis(TAGGED)).toBe(true);
    expect(isAis("!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23")).toBe(true);
    expect(isAis("$GPRMC,123519,A,4807.038,N,01131.000,E,022.4,084.4,230394,003.1,W*6A")).toBe(false);
    expect(isOwnShip("!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23")).toBe(true);
    expect(isOwnShip(VDM)).toBe(false);
  });

  it("prepends a checksummed c: TAG block only when missing", () => {
    const t = tagged(VDM, 1787234980123);
    expect(t).toBe(`\\c:1787234980123*${xorChecksum("c:1787234980123")}\\${VDM}`);
    expect(xorChecksum("s:2573010,c:1787234980")).toBe("03"); // Kystverket sample
    expect(tagged(TAGGED, 1)).toBe(TAGGED);
    expect(stripTag(t)).toBe(VDM);
  });

  it("keys the loop guard on payload and channel", () => {
    expect(payloadKey(VDM)).toBe("13HOI:0P0000VOHLCnHQKwvL05Ip/A");
    expect(payloadKey(tagged(VDM, 1))).toBe(payloadKey(VDM));
  });
});

describe("bbox", () => {
  it("is the radius in both axes, wider in longitude at high latitude", () => {
    const [minLat, minLon, maxLat, maxLon] = bbox({ lat: 60, lon: 10, radiusNm: 60 });
    expect(maxLat - minLat).toBeCloseTo(2, 5);
    expect(maxLon - minLon).toBeCloseTo(4, 2);
    expect(distanceNm(60, 10, 61, 10)).toBeCloseTo(60, 0);
  });
});

describe("sentences for a plain NMEA 0183 listener", () => {
  it("checks a sentence's checksum", () => {
    expect(validChecksum(VDM)).toBe(true);
    expect(validChecksum(VDM.replace("*23", "*24"))).toBe(false);
    expect(validChecksum(VDM.replace("13HOI", "13HOJ"))).toBe(false);
    expect(validChecksum("!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0")).toBe(false);
    expect(validChecksum(`${VDM}${VDM}`)).toBe(false); // two sentences run together by a lost line break
    expect(validChecksum(`${VDM}\r\n`)).toBe(true);
  });

  it("rewrites own ship as a received sentence with a matching checksum", () => {
    expect(asVDM("!AIVDO,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*21")).toBe(VDM);
    expect(asVDM(VDM)).toBe(VDM);
  });

  it("splits a message too long for one sentence, and leaves the rest alone", () => {
    const payload = "53HOI:02@GCdI77;?@1@E=B1HE=<Dh0000000016<Pj::4000D0PC52CClQ@00000000000";
    const body = `AIVDM,1,1,,A,${payload},2`;
    const parts = fragments(`!${body}*${xorChecksum(body)}`, 3);
    expect(parts).toEqual([
      "!AIVDM,2,1,3,A,53HOI:02@GCdI77;?@1@E=B1HE=<Dh0000000016<Pj::4000D0PC52CClQ@,0*09",
      "!AIVDM,2,2,3,A,00000000000,2*27",
    ]);
    expect(fragments(VDM, 3)).toEqual([VDM]);
    expect(fragments(parts[0], 4)).toEqual([parts[0]]); // already a fragment
  });
});
