// Sentence-level helpers. The plugin never decodes AIS itself; aiscast and the server's parser do that.

const TAG_BLOCK = /^\\[^\\]*\\/;
// Optional TAG block, then !AIVDM / !BSVDM / !AIVDO ... from any talker.
const AIS_SENTENCE = /^(\\[^\\]*\\)?[!$][A-Z]{2}VD[MO],/;

export function isAis(sentence: string): boolean {
  return AIS_SENTENCE.test(sentence);
}

export function isOwnShip(sentence: string): boolean {
  return /^(\\[^\\]*\\)?[!$][A-Z]{2}VDO,/.test(sentence);
}

export function stripTag(sentence: string): string {
  return sentence.replace(TAG_BLOCK, "");
}

export function xorChecksum(s: string): string {
  let sum = 0;
  for (let i = 0; i < s.length; i++) sum ^= s.charCodeAt(i);
  return sum.toString(16).toUpperCase().padStart(2, "0");
}

// An own-ship sentence rewritten as a received one, for a listener that must not take it for its own vessel.
// Expects no TAG block.
export function asVDM(sentence: string): string {
  const vdm = sentence.replace(/^([!$][A-Z]{2})VDO,/, "$1VDM,");
  if (vdm === sentence) return sentence;
  const body = vdm.split("*", 1)[0];
  return `${body}*${xorChecksum(body.slice(1))}`;
}

// Whether a sentence without a TAG block carries the checksum its characters add up to.
export function validChecksum(sentence: string): boolean {
  const m = /^[!$]([^*]*)\*([0-9A-Fa-f]{2})$/.exec(sentence.trim());
  return m !== null && xorChecksum(m[1]) === m[2].toUpperCase();
}

const SENTENCE_MAX = 82; // NMEA 0183's limit, counting the CR LF
const FRAGMENT_PAYLOAD = 60; // armoured characters per fragment, which keeps each one inside that limit

// A one-sentence AIS message longer than NMEA 0183 allows, as the fragments a receiver would have delivered;
// any other sentence as it is. An encoder that does not split leaves a class A static report (type 5) at
// about 90 characters, which a strict parser discards. `sequence` (0 to 9) ties the fragments together.
export function fragments(sentence: string, sequence: number): string[] {
  if (sentence.length + 2 <= SENTENCE_MAX) return [sentence];
  const f = sentence.split("*", 1)[0].split(",");
  if (f.length !== 7 || f[1] !== "1" || f[2] !== "1") return [sentence];
  const [head, , , , channel, payload, fill] = f;
  const count = Math.ceil(payload.length / FRAGMENT_PAYLOAD);
  if (count > 9) return [sentence];
  const out: string[] = [];
  for (let i = 0; i < count; i++) {
    const part = payload.slice(i * FRAGMENT_PAYLOAD, (i + 1) * FRAGMENT_PAYLOAD);
    const body = `${head.slice(1)},${count},${i + 1},${sequence},${channel},${part},${i === count - 1 ? fill : 0}`;
    out.push(`${head[0]}${body}*${xorChecksum(body)}`);
  }
  return out;
}

// The `c:` time of a sentence's TAG block, in milliseconds, or null without one. The unit is read as aiscast
// reads it: seconds, milliseconds, or microseconds by size.
export function tagTime(sentence: string): number | null {
  const fields = TAG_BLOCK.exec(sentence)?.[0].slice(1, -1).split("*", 1)[0];
  const value = Number(/(?:^|,)c:(\d+(?:\.\d*)?)(?=,|$)/.exec(fields ?? "")?.[1] ?? 0);
  if (value <= 0) return null;
  return value < 1e12 ? value * 1000 : value < 1e15 ? value : Math.floor(value / 1000);
}

// The date and time of an RMC sentence with a valid fix, or null for any other sentence.
export function rmcTime(sentence: string): number | null {
  const plain = stripTag(sentence).trim();
  if (!/^\$[A-Z]{2}RMC,/.test(plain) || !validChecksum(plain)) return null;
  const f = plain.split("*", 1)[0].split(",");
  const time = /^(\d\d)(\d\d)(\d\d)(\.\d*)?$/.exec(f[1] ?? "");
  const date = /^(\d\d)(\d\d)(\d\d)$/.exec(f[9] ?? "");
  if (f[2] !== "A" || !time || !date) return null;
  const year = Number(date[3]) + (Number(date[3]) < 80 ? 2000 : 1900);
  const at = Date.UTC(year, Number(date[2]) - 1, Number(date[1]), Number(time[1]), Number(time[2]), Number(time[3]));
  // Date.UTC carries a month 13 or a 31 February into the next, which would pass damage off as another date.
  const wrote = `${date[3]}-${date[2]}-${date[1]}T${time[1]}:${time[2]}:${time[3]}`;
  return new Date(at).toISOString().slice(2, 19) === wrote ? at : null;
}

// Prepend a NMEA 4.10 TAG block carrying the receive time (and a source label such as `n2k` for re-encoded
// sentences). A sentence with its own block keeps it, and gains the time when the block has none: aiscast would
// take one replayed from the offline queue without a time for a report heard now. A block that is damaged, or
// whose time cannot be read, is left alone, since a fresh time and checksum would pass it off as sound.
export function tagged(sentence: string, receivedAt: number, source?: string): string {
  const block = TAG_BLOCK.exec(sentence)?.[0];
  if (block) {
    const [body, sum, ...rest] = block.slice(1, -1).split("*");
    const fields = body.split(",");
    const unset = /^c:0+(\.0*)?$/; // zero is no time, however it is written
    const timed = fields.some((f) => f.startsWith("c:") && !unset.test(f));
    if (timed || rest.length > 0 || sum?.toUpperCase() !== xorChecksum(body)) return sentence;
    const tag = [...fields.filter((f) => f !== "" && !unset.test(f)), `c:${receivedAt}`].join(",");
    return `\\${tag}*${xorChecksum(tag)}\\${sentence.slice(block.length)}`;
  }
  const tag = `${source ? `s:${source},` : ""}c:${receivedAt}`; // 13 digits: aiscast reads that as milliseconds
  return `\\${tag}*${xorChecksum(tag)}\\${sentence}`;
}

// Where a sentence sits in a multi-sentence message, or null for a message that is one sentence. `id` is what
// ties the sentences together: the sequential message id and the channel.
export function fragmentOf(sentence: string): { id: string; index: number; last: boolean } | null {
  const f = stripTag(sentence).split(",", 5);
  if (f.length < 5 || f[1] === "1") return null;
  return { id: `${f[3]}/${f[4]}`, index: Number(f[2]), last: f[2] === f[1] };
}

// The armoured payload (6th field) plus channel, which is what aiscast dedupes on.
export function payloadKey(sentence: string): string {
  const f = stripTag(sentence).split(",");
  return f.length > 5 ? `${f[5]}/${f[4]}` : sentence;
}
