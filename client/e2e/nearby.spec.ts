import { expect, test, type Route } from "@playwright/test";
import { build } from "vite";

test("nearby links persist through movement but never cross vessels", async ({ page }) => {
  // Mount the real hook without waiting for the AIS stream to move a vessel.
  const result = await build({
    configFile: false, logLevel: "error",
    build: { write: false, lib: { entry: "e2e/nearby.fixture.ts", formats: ["iife"], name: "Probe" } },
    define: { "process.env.NODE_ENV": '"production"' },
  });
  const bundle = Array.isArray(result) ? result[0]! : result;
  if (!("output" in bundle)) throw new Error("Expected a browser bundle");
  await page.route("https://example.test/", route => route.fulfill({ contentType: "text/html", body: "<body></body>" }));
  await page.goto("https://example.test/");
  await page.addScriptTag({ content: bundle.output[0].code });
  const move = async (id: number, cell: string) => {
    await page.evaluate(detail => window.dispatchEvent(new CustomEvent("move-vessel", { detail })), { id, cell });
    await expect(page.locator("div")).toHaveAttribute("data-cell", cell);
  };
  const card = page.locator("div");
  await move(1, "/original");
  let capture!: (route: Route) => void;
  const next = new Promise<Route>(resolve => { capture = resolve; });
  await page.route("**/next", route => capture(route));
  await move(1, "/next");
  const request = await next;
  await expect(card).toHaveText("Seattle");
  await request.fulfill({ json: { stations: [{ kind: "tide", name: "Tacoma", url: "https://openwaters.io/tides/en/us/wa/tacoma/" }] } });
  await expect(card).toHaveText("Tacoma");
  const pending = new Promise<Route>(resolve => { capture = resolve; });
  await page.route("**/pending", route => capture(route));
  await move(2, "/pending");
  const second = await pending;
  await expect(card).toHaveText("none");
  await second.abort();
  await move(1, "/original");
  await expect(card).toHaveText("Seattle");
});
