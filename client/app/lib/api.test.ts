import { afterEach, expect, it, vi } from "vitest";
import { getTrack } from "./api";

afterEach(() => vi.unstubAllGlobals());

it("tells a range that needs an account from an API that did not answer", async () => {
  const ask = (status: number) => {
    vi.stubGlobal("fetch", async () => new Response("refused", { status }));
    return getTrack({ api: "https://ais.example" }, 257000001, { from: 0, to: 1 });
  };
  expect(await ask(403)).toBe("account");
  expect(await ask(429)).toBe("unavailable");
  expect(await ask(404)).toBe("unavailable");
});
