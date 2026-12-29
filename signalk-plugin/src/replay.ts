// Tells a recording being played back from what the boat hears now. A Signal K demo server, or a log played into
// one, delivers old traffic as if it had just arrived, and stamping it with the time it arrived would publish
// positions from years ago as current. Only what the inputs deliver is judged: the plugin's own offline queue is
// old by design.
import type { ServerAPI } from "@signalk/server-api";
import { fragmentOf, rmcTime, tagTime } from "./nmea.js";

export const STALE_AFTER = 5 * 60_000; // longer than any live input holds a sentence back
const DAY = 86_400_000;
const ROLLOVER = 1024 * 7 * DAY; // GPS counts weeks in ten bits, and an old receiver reports a date this far back
const VERDICT_TTL = 5_000; // the sentences of one message arrive back to back

// The ids signalk-server gives the inputs that --sample-nmea0183-data and --sample-n2k-data add. Part of that
// sample data carries no date at all, so no age check can catch it.
const SAMPLE_PROVIDERS = new Set(["nmea0183-sample-data", "n2k-sample-data"]);

// Whether the server itself says it is playing a recording: its bundled sample data, or a log, given with --data
// or as a file connection. A played log reaches a plugin's NMEA 0183 event without the log's times.
export function playingRecording(app: ServerAPI): boolean {
  // Not part of ServerAPI: the server hands a plugin a copy of itself, settings and arguments included.
  const server = app as unknown as {
    argv?: { data?: unknown };
    config?: { settings?: { pipedProviders?: unknown } };
  };
  if (server.argv?.data) return true;
  const providers = server.config?.settings?.pipedProviders;
  return (
    Array.isArray(providers) &&
    providers.some((p: Provider) => p?.enabled !== false && (SAMPLE_PROVIDERS.has(p?.id ?? "") || playsLog(p)))
  );
}

interface Provider {
  id?: string;
  enabled?: boolean;
  pipeElements?: { type?: string; options?: { type?: string; subOptions?: { dataType?: string } } }[];
}

// "Multiplexed" is the format Signal K logs in, so a connection read that way is always a log. The server's own
// settings/multiplexed.json names the reader as a pipe element of its own.
function playsLog(provider: Provider): boolean {
  return (
    provider?.pipeElements?.some(
      (e) =>
        e?.type === "providers/multiplexedlog" ||
        (e?.options?.type === "FileStream" && e.options.subOptions?.dataType === "Multiplexed"),
    ) ?? false
  );
}

// A time that may come from a GPS. A receiver past its week rollover dates everything a multiple of 1024 weeks
// early and is still reporting live.
function isStaleFix(time: number, now: number): boolean {
  const age = now - time;
  if (age <= STALE_AFTER) return false;
  const rollovers = Math.round(age / ROLLOVER);
  const corrected = age - rollovers * ROLLOVER; // negative while this computer's clock is behind
  return rollovers < 1 || corrected > STALE_AFTER || corrected < -DAY;
}

// A timestamp from the server: an NMEA 2000 message carries a string, and a Signal K value a string or a Date. The
// server stamps what it hears live with this computer's clock, and keeps the recorded time on what it reads from
// a log. NaN when there is none.
function millis(timestamp: unknown): number {
  if (timestamp instanceof Date) return timestamp.getTime();
  if (typeof timestamp !== "string") return NaN;
  const iso = timestamp.replace(/^(\d{4}-\d\d-\d\d)-/, "$1T"); // older canboat joins date and time with "-"
  return Date.parse(/(Z|[+-]\d\d:?\d\d)$/.test(iso) ? iso : `${iso}Z`); // canboat writes UTC
}

export class ReplayFilter {
  held: { time: number; at: number } | null = null; // the latest thing held back, for the status line
  private currentAt = -Infinity; // when a current GPS date last arrived on the NMEA 0183 inputs
  private oldDate: number | null = null; // an old GPS date on those inputs, until a current one arrives
  private verdicts = new Map<string, { time: number | null; at: number }>(); // open multi-sentence messages

  // Every sentence from an NMEA 0183 input. AIS carries no date of its own, so a log's GPS sentences are what
  // date the AIS beside them.
  hear(sentence: string, now: number): void {
    const time = rmcTime(sentence);
    if (time === null) return;
    if (isStaleFix(time, now)) this.oldDate = time;
    else {
      this.currentAt = now;
      this.oldDate = null;
    }
  }

  // Whether an AIS sentence from an NMEA 0183 input is old. Its own TAG time decides when it has one. A later
  // sentence without one goes with the first of its message.
  holds(sentence: string, now: number): boolean {
    const fragment = fragmentOf(sentence);
    const first = fragment && fragment.index > 1 ? this.verdicts.get(fragment.id) : undefined;
    const tag = tagTime(sentence);
    let time: number | null;
    if (tag !== null) time = isStaleFix(tag, now) ? tag : null;
    else if (first && now - first.at < VERDICT_TTL) time = first.time;
    else time = this.inputDate(now);
    if (fragment?.index === 1) this.verdicts.set(fragment.id, { time, at: now }); // one per sequence id and channel
    return this.hold(time, now);
  }

  // Whether an NMEA 2000 message is old.
  holdsFrame(timestamp: unknown, now: number): boolean {
    const time = millis(timestamp); // a frame's stamp is no GPS date, so no rollover allowance
    return this.hold(now - time > STALE_AFTER ? time : null, now);
  }

  // Whether the Signal K position is old. A replayed sentence that carries only a time of day is dated today by
  // the server, so an old date on the inputs holds the position too.
  holdsFix(timestamp: unknown, now: number): boolean {
    const time = millis(timestamp);
    return this.hold(isStaleFix(time, now) ? time : this.inputDate(now), now);
  }

  // A second GPS with a current date outranks one with an old date.
  private inputDate(now: number): number | null {
    return now - this.currentAt > STALE_AFTER ? this.oldDate : null;
  }

  private hold(time: number | null, now: number): boolean {
    if (time === null) return false;
    this.held = { time, at: now };
    return true;
  }
}
