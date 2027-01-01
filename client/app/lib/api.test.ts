import { afterEach, expect, it, vi } from "vitest";
import { getTrack } from "./api";

afterEach(() => vi.unstubAllGlobals());

it("tells a track the free tiers do not reach from an API that did not answer", async () => {
  const ask = (status: number, body = "refused") => {
    vi.stubGlobal("fetch", async () => new Response(body, { status }));
    return getTrack({ api: "https://ais.example" }, 257000001, { from: 0, to: 1 });
  };
  expect(await ask(403)).toBe("account");
  expect(await ask(429, "history limit: 100 different vessels")).toBe("vessels");
  expect(await ask(429, "rate limited: 12 track requests a minute")).toBe("unavailable");
  expect(await ask(404)).toBe("unavailable");
});
