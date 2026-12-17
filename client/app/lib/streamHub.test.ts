import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { BBox } from "./stream";
import { Hub, HUB_HEARTBEAT, plan, SHARED_FULL_RETRY, wants, type TabView, type ToHub, type ToTab } from "./streamHub";

const OSLO: BBox = [59, 10, 60, 11];
const HELSINKI: BBox = [60, 24, 61, 25];
const INSIDE_OSLO: BBox = [59.2, 10.2, 59.8, 10.8];

function view(over: Partial<TabView> = {}): TabView {
  return { bbox: [], mmsi: [], visible: true, active: 0, ...over };
}

describe("plan", () => {
  it("subscribes to every tab's boxes and follows", () => {
    const p = plan([view({ bbox: [OSLO], mmsi: [1] }), view({ bbox: [HELSINKI], mmsi: [2] })]);
    expect(p.bbox).toEqual([OSLO, HELSINKI]);
    expect(p.mmsi).toEqual([1, 2]);
    expect(p.served).toEqual([true, true]);
  });

  it("counts a box another tab covers once", () => {
    const p = plan([view({ bbox: [OSLO], active: 2 }), view({ bbox: [INSIDE_OSLO], active: 1 })], { area: 1 });
    expect(p.bbox).toEqual([OSLO]);
    expect(p.served).toEqual([true, true]);
  });

  it("follows a vessel two tabs follow once", () => {
    expect(plan([view({ mmsi: [1] }), view({ mmsi: [1] })]).mmsi).toEqual([1]);
  });

  it("gives the area cap to the visible tab before a hidden one", () => {
    const hidden = view({ bbox: [OSLO], visible: false, active: 9 });
    const shown = view({ bbox: [HELSINKI], visible: true, active: 1 });
    const p = plan([hidden, shown], { area: 1 });
    expect(p.bbox).toEqual([HELSINKI]);
    expect(p.served).toEqual([false, true]);
  });

  it("gives the area cap to the most recently active of two visible tabs", () => {
    const p = plan([view({ bbox: [OSLO], active: 1 }), view({ bbox: [HELSINKI], active: 2 })], { area: 1.5 });
    expect(p.bbox).toEqual([HELSINKI]);
    expect(p.served).toEqual([false, true]);
  });

  it("keeps a tab's follows when its boxes do not fit", () => {
    const p = plan([view({ bbox: [OSLO], active: 2 }), view({ bbox: [HELSINKI], mmsi: [7], active: 1 })], { area: 1 });
    expect(p.mmsi).toEqual([7]);
    expect(p.served).toEqual([true, false]);
    expect(p.following).toEqual([true, true]);
  });

  it("serves a tab with no boxes", () => {
    expect(plan([view({ mmsi: [1] })], { area: -1 }).served).toEqual([true]);
  });

  it("stops following at the key's limit, keeping the active tab's", () => {
    const p = plan([view({ mmsi: [1, 2], active: 1 }), view({ mmsi: [3], active: 2 })], { mmsis: 2 });
    expect(p.mmsi).toEqual([3]);
    expect(p.served).toEqual([false, true]);
    expect(p.following).toEqual([false, true]);
  });

  it("leaves out the boxes of a tab whose follows do not fit", () => {
    const p = plan([view({ bbox: [OSLO], mmsi: [1, 2], active: 1 }), view({ mmsi: [3], active: 2 })], { mmsis: 2 });
    expect(p.bbox).toEqual([]);
    expect(p.served).toEqual([false, true]);
    expect(p.following).toEqual([false, true]);
  });

  it("still fits a later tab after one that did not", () => {
    const p = plan([view({ mmsi: [1, 2, 3], active: 2 }), view({ mmsi: [4], active: 1 })], { mmsis: 2 });
    expect(p.mmsi).toEqual([4]);
    expect(p.following).toEqual([false, true]);
  });

  it("leaves out a tab whose follows do not all fit, even if some are in already", () => {
    const p = plan([view({ mmsi: [1], active: 2 }), view({ mmsi: [1, 2], active: 1 })], { mmsis: 1 });
    expect(p.mmsi).toEqual([1]);
    expect(p.following).toEqual([true, false]);
  });

  it("follows for a tab with boxes on a key that may only follow", () => {
    const p = plan([view({ bbox: [OSLO], mmsi: [1] })], { area: -1 });
    expect(p).toEqual({ bbox: [], mmsi: [1], served: [false], following: [true] });
  });

  it("counts a vessel another tab follows once against the limit", () => {
    const p = plan([view({ mmsi: [1], active: 2 }), view({ mmsi: [1], active: 1 })], { mmsis: 1 });
    expect(p.mmsi).toEqual([1]);
    expect(p.served).toEqual([true, true]);
  });

  it("has no cap without limits or with an area of 0", () => {
    const tabs = [view({ bbox: [[-90, -180, 90, 180]] }), view({ bbox: [OSLO] })];
    expect(plan(tabs).served).toEqual([true, true]);
    expect(plan(tabs, { area: 0 }).served).toEqual([true, true]);
  });

  it("plans within the first allowance that serves every tab", () => {
    // A Fleet plan follows by MMSI only; the token's own allowance takes 400 square degrees.
    const allowances = [
      { allowance: "plan", area: -1, mmsis: 500 },
      { allowance: "own", area: 400, mmsis: 50 },
    ];
    const limits = { area: 400, mmsis: 50, allowances };
    const p = plan([view({ bbox: [OSLO], mmsi: [1] })], limits);
    expect(p.bbox).toEqual([OSLO]);
    expect(p.served).toEqual([true]);
    const many = Array.from({ length: 300 }, (_, i) => i + 1);
    expect(plan([view({ mmsi: many })], limits).mmsi).toHaveLength(300);
  });

  it("plans within the allowance that serves the most when none serves all", () => {
    const allowances = [
      { allowance: "plan", area: -1, mmsis: 500 },
      { allowance: "own", area: 400, mmsis: 50 },
    ];
    const p = plan([view({ bbox: [[-90, -180, 90, 180]], mmsi: [1], active: 2 }), view({ bbox: [OSLO], active: 1 })], {
      allowances,
    });
    expect(p.bbox).toEqual([OSLO]);
    expect(p.following).toEqual([true, true]);
    expect(p.served).toEqual([false, true]);
  });
});

describe("wants", () => {
  const tab = { ...view({ bbox: [OSLO], mmsi: [9] }), served: true, following: true };

  it("takes positions inside its boxes, edges included", () => {
    expect(wants(tab, { mmsi: 1, lat: 59.5, lon: 10.5 })).toBe(true);
    expect(wants(tab, { mmsi: 1, lat: 60, lon: 11 })).toBe(true);
    expect(wants(tab, { mmsi: 1, lat: 60.5, lon: 24.5 })).toBe(false);
  });

  it("takes a followed vessel anywhere, and one with no position", () => {
    expect(wants(tab, { mmsi: 9, lat: 0, lon: 0 })).toBe(true);
    expect(wants(tab, { mmsi: 9 })).toBe(true);
    expect(wants(tab, { mmsi: 1 })).toBe(false);
  });

  it("takes nothing it follows when its follows did not fit", () => {
    const left = { ...tab, served: false, following: false };
    expect(wants(left, { mmsi: 9, lat: 59.5, lon: 10.5 })).toBe(false);
    expect(wants(left, { mmsi: 9 })).toBe(false);
  });

  it("takes only its follows when its boxes are not served", () => {
    const unserved = { ...tab, served: false };
    expect(wants(unserved, { mmsi: 1, lat: 59.5, lon: 10.5 })).toBe(false);
    expect(wants(unserved, { mmsi: 9, lat: 59.5, lon: 10.5 })).toBe(true);
  });
});

class FakeSocket {
  static all: FakeSocket[] = [];
  readyState = 0;
  sent: unknown[] = [];
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  constructor(readonly url: string) {
    FakeSocket.all.push(this);
  }
  send(data: string) {
    this.sent.push(JSON.parse(data));
  }
  close() {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.onclose?.();
  }
  open(limits: Record<string, unknown> = {}) {
    this.readyState = 1;
    this.frame({ type: "welcome", limits });
  }
  frame(f: unknown) {
    this.onmessage?.({ data: JSON.stringify(f) });
  }
}

class FakePort {
  got: ToTab[] = [];
  onmessage: ((e: MessageEvent<ToHub>) => void) | null = null;
  postMessage(msg: ToTab) {
    this.got.push(msg);
  }
  say(msg: ToHub) {
    this.onmessage?.({ data: msg } as MessageEvent<ToHub>);
  }
  events() {
    return this.got.flatMap((m) => (m.type === "event" ? [JSON.parse(m.data).mmsi] : []));
  }
  last() {
    return this.got.filter((m) => m.type === "status").at(-1);
  }
}

describe("Hub", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    FakeSocket.all = [];
  });
  afterEach(() => vi.useRealTimers());

  function setup() {
    const hub = new Hub("ws://x/v1/stream", (u) => new FakeSocket(u) as unknown as WebSocket);
    const a = new FakePort();
    const b = new FakePort();
    hub.add(a);
    hub.add(b);
    return { hub, a, b };
  }

  it("opens one socket for two tabs and subscribes to their union once welcomed", () => {
    const { a, b } = setup();
    expect(FakeSocket.all).toHaveLength(0);
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI], mmsi: [5] }) });
    expect(FakeSocket.all).toHaveLength(1);
    const ws = FakeSocket.all[0]!;
    expect(ws.sent).toEqual([]);
    ws.open();
    expect(ws.sent).toEqual([{ type: "subscribe", bbox: [OSLO, HELSINKI], mmsi: [5] }]);
    expect(a.last()).toMatchObject({ state: "live", served: true });
  });

  it("passes each tab only the events in its view", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI], mmsi: [5] }) });
    const ws = FakeSocket.all[0]!;
    ws.open();
    ws.frame({ type: "event", mmsi: 1, lat: 59.5, lon: 10.5 });
    ws.frame({ type: "event", mmsi: 2, lat: 60.5, lon: 24.5 });
    ws.frame({ type: "event", mmsi: 5 });
    expect(a.events()).toEqual([1]);
    expect(b.events()).toEqual([2, 5]);
  });

  it("resubscribes only when the union changes", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    const ws = FakeSocket.all[0]!;
    ws.open();
    b.say({ type: "view", ...view({ bbox: [INSIDE_OSLO] }) });
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    expect(ws.sent).toHaveLength(1);
    a.say({ type: "close" });
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [INSIDE_OSLO], mmsi: [] });
  });

  it("tells a tab when another takes the area it needs", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO], active: 1 }) });
    const ws = FakeSocket.all[0]!;
    ws.open({ area: 1.5 });
    b.say({ type: "view", ...view({ bbox: [HELSINKI], active: 2 }) });
    expect(a.last()).toMatchObject({ served: false });
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [HELSINKI], mmsi: [] });
    ws.frame({ type: "event", mmsi: 1, lat: 59.5, lon: 10.5 });
    expect(a.events()).toEqual([]);
  });

  it("tells a tab when its follows do not fit, and passes it none of them", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ mmsi: [1], active: 1 }) });
    const ws = FakeSocket.all[0]!;
    ws.open({ mmsis: 1 });
    b.say({ type: "view", ...view({ mmsi: [2], active: 2 }) });
    expect(a.last()).toMatchObject({ served: false });
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [], mmsi: [2] });
    ws.frame({ type: "event", mmsi: 1 });
    ws.frame({ type: "event", mmsi: 2 });
    expect(a.events()).toEqual([]);
    expect(b.events()).toEqual([2]);
  });

  it("tells a tab already left out when its follows stop fitting too", () => {
    const { hub, a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO], mmsi: [1], active: 1 }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI], active: 2 }) });
    const ws = FakeSocket.all[0]!;
    ws.open({ area: 1, mmsis: 2 });
    expect(a.last()).toMatchObject({ served: false, following: true });
    // A third tab, more recently active, takes both follows the key allows.
    const c = new FakePort();
    hub.add(c);
    c.say({ type: "view", ...view({ mmsi: [2, 3], active: 3 }) });
    expect(a.last()).toMatchObject({ served: false, following: false });
    ws.frame({ type: "event", mmsi: 1 });
    expect(a.events()).toEqual([]);
  });

  it("unsubscribes when no tab wants anything, and closes the socket when the last tab goes", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view() });
    const ws = FakeSocket.all[0]!;
    ws.open();
    a.say({ type: "view", ...view() });
    expect(ws.sent.at(-1)).toEqual({ type: "unsubscribe" });
    a.say({ type: "close" });
    expect(ws.readyState).toBe(1);
    b.say({ type: "close" });
    expect(ws.readyState).toBe(3);
    vi.advanceTimersByTime(60e3);
    expect(FakeSocket.all).toHaveLength(1);
  });

  it("subscribes past the welcome's limits when another of the token's allowances admits it", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [[0, 0, 40, 40]] }) });
    const ws = FakeSocket.all[0]!;
    ws.readyState = 1;
    ws.frame({
      type: "welcome",
      limits: { area: 400 },
      allowances: [
        { allowance: "contributor", mmsis: 100 },
        { allowance: "own", area: 400 },
      ],
    });
    expect(ws.sent).toEqual([{ type: "subscribe", bbox: [[0, 0, 40, 40]], mmsi: [] }]);
  });

  it("plans within its own limits when a shared allowance has no stream free, then tries it again", () => {
    const { a } = setup();
    const wide: BBox = [0, 0, 40, 40];
    a.say({ type: "view", ...view({ bbox: [wide], mmsi: [5] }) });
    const ws = FakeSocket.all[0]!;
    ws.readyState = 1;
    ws.frame({
      type: "welcome",
      limits: { area: 400, mmsis: 50 },
      allowances: [
        { allowance: "contributor", mmsis: 100 },
        { allowance: "own", area: 400, mmsis: 50 },
      ],
    });
    expect(ws.sent).toEqual([{ type: "subscribe", bbox: [wide], mmsi: [5] }]);
    ws.frame({ type: "error", error: "concurrent connections per key exceeded" });
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [], mmsi: [5] });
    expect(a.last()).toMatchObject({ state: "live", served: false, following: true });
    expect((a.last() as { limits?: Record<string, unknown> }).limits?.allowances).toBeUndefined();
    vi.advanceTimersByTime(SHARED_FULL_RETRY + HUB_HEARTBEAT);
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [wide], mmsi: [5] });
  });

  it("forgets a tab it has not heard from", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    const ws = FakeSocket.all[0]!;
    ws.open();
    for (let i = 0; i < 20; i++) {
      vi.advanceTimersByTime(20e3);
      b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    }
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [HELSINKI], mmsi: [] });
    // Back from being frozen, it is a tab again.
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    expect(ws.sent.at(-1)).toEqual({ type: "subscribe", bbox: [HELSINKI, OSLO], mmsi: [] });
  });

  it("backs off while refused and resubscribes after it reconnects", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    const first = FakeSocket.all[0]!;
    first.frame({ type: "error", error: "concurrent connections per user exceeded" });
    first.close();
    expect(a.last()).toMatchObject({ state: "refused" });
    vi.advanceTimersByTime(999);
    expect(FakeSocket.all).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeSocket.all).toHaveLength(2);
    FakeSocket.all[1]!.close();
    vi.advanceTimersByTime(1999);
    expect(FakeSocket.all).toHaveLength(2);
    vi.advanceTimersByTime(1);
    const third = FakeSocket.all[2]!;
    third.open();
    expect(a.last()).toMatchObject({ state: "live" });
    expect(third.sent).toEqual([{ type: "subscribe", bbox: [OSLO], mmsi: [] }]);
  });

  it("reports a stream that keeps failing once, until it is welcomed again", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    const faults = () => a.got.flatMap((m) => (m.type === "status" && m.fault ? [m.fault] : []));
    const fail = (n: number) => {
      for (let i = 0; i < n; i++) {
        FakeSocket.all.at(-1)!.close();
        vi.advanceTimersByTime(30e3);
        // A live tab keeps telling the hub its view, or the hub forgets it.
        a.say({ type: "view", ...view({ bbox: [OSLO] }) });
      }
    };
    fail(4);
    expect(faults()).toEqual([]);
    fail(3);
    expect(faults()).toEqual(["no welcome after 5 attempts"]);
    FakeSocket.all.at(-1)!.open();
    fail(5);
    expect(faults()).toHaveLength(2);
  });

  it("counts only closes while online", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    const close = (n: number) => {
      for (let i = 0; i < n; i++) {
        FakeSocket.all.at(-1)!.close();
        vi.advanceTimersByTime(30e3);
        a.say({ type: "view", ...view({ bbox: [OSLO] }) });
      }
    };
    vi.stubGlobal("navigator", { onLine: false });
    try {
      close(6);
    } finally {
      vi.unstubAllGlobals();
    }
    const faults = () => a.got.flatMap((m) => (m.type === "status" && m.fault ? [m.fault] : []));
    expect(faults()).toEqual([]);
    close(5);
    expect(faults()).toEqual(["no welcome after 5 attempts"]);
  });

  it("does not count closes while refused", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    FakeSocket.all[0]!.frame({ type: "error", error: "concurrent connections per user exceeded" });
    for (let i = 0; i < 6; i++) {
      FakeSocket.all.at(-1)!.close();
      vi.advanceTimersByTime(30e3);
    }
    expect(a.got.some((m) => m.type === "status" && m.fault)).toBe(false);
  });

  it("reports an error frame it does not expect, to one tab", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    FakeSocket.all[0]!.frame({ type: "error", error: "token revoked" });
    FakeSocket.all[0]!.frame({ type: "error", error: "bad frame" });
    const faults = [a, b].flatMap((p) => p.got.flatMap((m) => (m.type === "status" && m.fault ? [m.fault] : [])));
    expect(faults).toEqual(["server error: bad frame"]);
  });

  it("holds no timers once its last tab goes, and starts again with the next", () => {
    const { a } = setup();
    expect(vi.getTimerCount()).toBe(0);
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    FakeSocket.all[0]!.open();
    expect(vi.getTimerCount()).toBe(1);
    a.say({ type: "close" });
    expect(vi.getTimerCount()).toBe(0);
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    expect(FakeSocket.all).toHaveLength(2);
    const before = a.got.length;
    vi.advanceTimersByTime(5e3);
    expect(a.got.length).toBe(before + 1);
  });

  it("keeps one heartbeat while any tab remains", () => {
    const { a, b } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    FakeSocket.all[0]!.open();
    expect(vi.getTimerCount()).toBe(1);
    a.say({ type: "close" });
    expect(vi.getTimerCount()).toBe(1);
    // A tab that goes quiet is reaped while the other keeps talking.
    b.say({ type: "close" });
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    for (let i = 0; i < 12; i++) {
      vi.advanceTimersByTime(20e3);
      b.say({ type: "view", ...view({ bbox: [HELSINKI] }) });
    }
    expect(vi.getTimerCount()).toBe(1);
    const before = b.got.length;
    vi.advanceTimersByTime(5e3);
    expect(b.got.length).toBe(before + 1);
  });

  it("holds no timers when its last tab is reaped", () => {
    const { a } = setup();
    a.say({ type: "view", ...view({ bbox: [OSLO] }) });
    FakeSocket.all[0]!.open();
    vi.advanceTimersByTime(4 * 60e3);
    expect(FakeSocket.all[0]!.readyState).toBe(3);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("tells its tabs it is alive", () => {
    const { a } = setup();
    a.say({ type: "view", ...view() });
    const before = a.got.length;
    vi.advanceTimersByTime(5e3);
    expect(a.got.length).toBe(before + 1);
  });
});
