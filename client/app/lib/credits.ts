/** The network's own credit, which the server's every credit line opens with. */
export const OWN_CREDIT = "Open Waters AIS (https://openwaters.io/ais/)";

/** A credit without the network's own credit it opens with. */
const sourceOwn = (credit: string) => (credit.startsWith(OWN_CREDIT) ? credit.slice(OWN_CREDIT.length).replace(/^\.\s*/, "") : credit);
const sentence = (s: string) => (/[.!?]$/.test(s) ? s : `${s}.`);

/**
 * The credit lines a vessel's page owes, one per source. The track says which sources drew the
 * positions on screen, and the live event the source of the latest one. The live event's licence
 * belongs to that source's line alone: appended to a combined credit it would read as covering the
 * track's other sources too. With nothing live and nothing but the network's own credit on the
 * track there is nothing to credit, so the page shows no line.
 */
export function vesselCredits(
  track: Record<string, string> | undefined,
  live: { credit?: string; license?: string } | undefined,
): string[] {
  const lines = new Map<string, string>();
  for (const c of Object.values(track ?? {})) {
    const theirs = sourceOwn(c);
    if (theirs) lines.set(theirs, theirs);
  }
  let own = OWN_CREDIT;
  if (live?.credit) {
    const theirs = sourceOwn(live.credit);
    // A credit that already names its licence is not told it twice.
    const licence = live.license && !live.credit.includes(live.license) ? ` Licence: ${live.license}.` : "";
    if (theirs) lines.set(theirs, `${sentence(theirs)}${licence}`);
    else own += `.${licence}`;
  }
  if (!live?.credit && !lines.size) return [];
  return [sentence(own), ...[...lines.values()].map(sentence)];
}

export interface CreditPart {
  text: string;
  /** Set when the text is a web address. */
  href?: string;
}

/** A credit split into plain text and the web addresses in it, which a credit has to link. */
export function creditParts(credit: string): CreditPart[] {
  const parts: CreditPart[] = [];
  let at = 0;
  for (const m of credit.matchAll(/https?:\/\/[^\s)]+/g)) {
    // Sentence punctuation after an address is not part of it.
    const url = m[0].replace(/[.,;:]+$/, "");
    if (m.index > at) parts.push({ text: credit.slice(at, m.index) });
    parts.push({ text: url, href: url });
    at = m.index + url.length;
  }
  if (at < credit.length) parts.push({ text: credit.slice(at) });
  return parts;
}

const esc = (s: string) => s.replace(/[&<>"]/g, (c) => `&#${c.charCodeAt(0)};`);

/** A credit as the map's attribution control takes it: HTML with its web addresses linked. */
export function creditHtml(credit: string): string {
  return creditParts(credit)
    .map((p) => (p.href ? `<a href="${esc(p.href)}" rel="noopener">${esc(p.text)}</a>` : esc(p.text)))
    .join("");
}
