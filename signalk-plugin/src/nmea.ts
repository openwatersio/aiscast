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

// Prepend a NMEA 4.10 TAG block carrying the receive time (and a source label such as `n2k` for re-encoded
// sentences), unless the sentence already has one.
export function tagged(sentence: string, receivedAt: number, source?: string): string {
  if (TAG_BLOCK.test(sentence)) return sentence;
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
