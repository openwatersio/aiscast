import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { CreditLine } from "../components/ui/CreditLine";
import { creditHtml, creditParts, OWN_CREDIT, vesselCredits } from "./credits";

const kystverket = "Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration.";
const aishub = "Data: AISHub contributors (https://www.aishub.net)";

describe("vesselCredits", () => {
  it("credits a historical-only track's source, so AISHub's link is there without a live event", () => {
    const lines = vesselCredits({ "aishub": `${OWN_CREDIT}. ${aishub}` }, undefined);
    expect(lines).toEqual([`${OWN_CREDIT}.`, `${aishub}.`]);
  });

  it("puts a live event's licence on its own source alone, beside another source's track credit", () => {
    const lines = vesselCredits(
      { aishub: `${OWN_CREDIT}. ${aishub}`, kystverket: `${OWN_CREDIT}. ${kystverket}` },
      { credit: `${OWN_CREDIT}. ${kystverket}`, license: "NLOD-2.0" },
    );
    expect(lines).toEqual([`${OWN_CREDIT}.`, `${aishub}.`, `${kystverket} Licence: NLOD-2.0.`]);
    expect(lines.filter((l) => l.includes("Licence")).join("")).not.toContain("AISHub");
  });

  it("does not hang a volunteer's licence on the historical source", () => {
    const lines = vesselCredits({ "aishub": `${OWN_CREDIT}. ${aishub}` }, { credit: OWN_CREDIT, license: "CC0-1.0" });
    expect(lines).toEqual([`${OWN_CREDIT}. Licence: CC0-1.0.`, `${aishub}.`]);
  });

  it("states a licence once when the credit already names it", () => {
    const credit = `${OWN_CREDIT}. Source: Fintraffic, license CC 4.0 BY`;
    expect(vesselCredits(undefined, { credit, license: "CC 4.0 BY" })).toEqual([`${OWN_CREDIT}.`, "Source: Fintraffic, license CC 4.0 BY."]);
  });

  it("shows only what the live event carried when the track names nothing", () => {
    expect(vesselCredits({}, { credit: OWN_CREDIT })).toEqual([`${OWN_CREDIT}.`]);
    expect(vesselCredits(undefined, { credit: `${OWN_CREDIT}. aisstream.io` })).toEqual([`${OWN_CREDIT}.`, "aisstream.io."]);
  });

  it("shows nothing when nothing live and the track's sources are all the network's own", () => {
    expect(vesselCredits({ station: OWN_CREDIT }, undefined)).toEqual([]);
    expect(vesselCredits({}, undefined)).toEqual([]);
    expect(vesselCredits(undefined, {})).toEqual([]);
  });

  it("says one source once when the track and the live event both carry it", () => {
    const lines = vesselCredits({ aishub: `${OWN_CREDIT}. ${aishub}` }, { credit: `${OWN_CREDIT}. ${aishub}` });
    expect(lines).toEqual([`${OWN_CREDIT}.`, `${aishub}.`]);
  });
});

describe("credit links", () => {
  it("splits a credit at its web addresses and leaves a closing sentence stop out of them", () => {
    expect(creditParts(`${aishub}.`)).toEqual([
      { text: "Data: AISHub contributors (" },
      { text: "https://www.aishub.net", href: "https://www.aishub.net" },
      { text: ")." },
    ]);
    expect(creditParts("See https://example.org/terms.")).toEqual([
      { text: "See " },
      { text: "https://example.org/terms", href: "https://example.org/terms" },
      { text: "." },
    ]);
  });

  it("renders the page's credit with AISHub's link and the network's", () => {
    const html = renderToStaticMarkup(createElement(CreditLine, { text: vesselCredits({ aishub: `${OWN_CREDIT}. ${aishub}` }, undefined).join(" ") }));
    expect(html).toContain('<a href="https://www.aishub.net" rel="noopener">https://www.aishub.net</a>');
    expect(html).toContain('<a href="https://openwaters.io/ais/" rel="noopener">https://openwaters.io/ais/</a>');
  });

  it("builds the map attribution's HTML the same way, escaping the rest", () => {
    expect(creditHtml(aishub)).toBe('Data: AISHub contributors (<a href="https://www.aishub.net" rel="noopener">https://www.aishub.net</a>)');
    expect(creditHtml("<b>x</b> & https://a.example/?q=1&r=2")).toBe(
      '&#60;b&#62;x&#60;/b&#62; &#38; <a href="https://a.example/?q=1&#38;r=2" rel="noopener">https://a.example/?q=1&#38;r=2</a>',
    );
  });
});
