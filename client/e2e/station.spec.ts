import { randomBytes } from "node:crypto";
import { stationToken } from "./auth";
import { API, heardFromVolunteer } from "./data";
import { expect, test } from "./fixtures";

test("a station page hydrates cleanly though its vessels' ages move on between server and browser", async ({ page }) => {
  const id = await heardFromVolunteer();
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(e.message));
  page.on("console", (m) => m.type() === "error" && /hydrat/i.test(m.text()) && errors.push(m.text()));
  // The browser's clock ten seconds on from the server's, as a slow load would leave it.
  await page.clock.setFixedTime(Date.now() + 10_000);
  await page.goto(`/ais/stations/${id}`);
  // Hydrated once React has claimed the server's heading.
  await page.waitForFunction(() => Object.keys(document.querySelector("h1") ?? {}).some((k) => k.startsWith("__reactFiber")));
  await expect(page.getByRole("link", { name: /MMSI \d+/ }).first()).toBeVisible();
  expect(errors).toEqual([]);
});

test("a station page without the series' figures leaves out its chart and footprint", async ({ page }) => {
  // The e2e server runs without ClickHouse, so it serves no hours, types, or coverage cells.
  const id = await heardFromVolunteer();
  const coverage = page.waitForResponse((r) => r.url().includes("/v1/coverage/tiles.json?station="));
  await page.goto(`/ais/stations/${id}`);
  await expect(page.getByText(/^Last heard /)).toBeVisible();
  await expect(page.getByRole("img", { name: /^Messages per hour/ })).toHaveCount(0);
  // Once the coverage request has had its answer, which here is none, and the map has its style.
  expect((await coverage).ok()).toBe(false);
  await expect.poll(() => page.evaluate(() => window.aiscastMap?.isStyleLoaded() ?? false)).toBe(true);
  expect(await page.evaluate(() => Boolean(window.aiscastMap?.getSource("footprint")))).toBe(false);
});

const setupId = "station:ed25519:" + "A".repeat(43);
const setupUrl = `/ais/stations/${setupId}?setup=1`;
const report = (seconds: number) => ({
  station: { station: setupId, last_seen: new Date(seconds * 1000).toISOString(), last_age_s: 1, via: "mqtt" },
});

test("a new token station goes from waiting to confirmed without a reload", async ({ page }) => {
  let received = false;
  await page.route("**/v1/stations/*", (route) => {
    expect(decodeURIComponent(route.request().url())).toMatch(new RegExp("/v1/stations/" + setupId + "$"));
    expect(route.request().headers().authorization).toBeUndefined();
    return route.fulfill(received ? { json: report(100) } : { status: 404 });
  });
  await page.goto(setupUrl);
  await expect(page.getByText("Waiting for a report from this station")).toBeVisible();
  await expect(page.getByText(/Enable the Open Waters output/)).toBeVisible();
  await expect(page.getByText(/If unsure, choose NMEA/)).toBeVisible();
  received = true;
  await expect(page.getByText("Open Waters received a new report")).toBeVisible();
  await expect(page.getByText(/Last connection: MQTT/)).toBeVisible();
  await expect(page.getByRole("link", { name: "View station activity" })).toHaveAttribute("href", "/ais/stations/" + setupId);
});

test("a reused token needs an advancing receipt and survives an unavailable API", async ({ page }) => {
  let step = 0;
  await page.route("**/v1/stations/*", (route) => {
    step++;
    return route.fulfill(step === 2 ? { status: 503 } : { json: report(step < 4 ? 100 : 105) });
  });
  await page.goto(setupUrl);
  const again = page.getByRole("button", { name: "Check again" });
  await expect(page.getByText(/Recently active/)).toBeVisible();
  await again.click();
  await expect(page.getByText(/couldn’t check/)).toBeVisible();
  await again.click();
  await expect(page.getByText(/Recently active/)).toBeVisible();
  await again.click();
  await expect(page.getByText("Open Waters received a new report")).toBeVisible();
});

test("the station search checks public IDs and never offers to check a credential", async ({ page }) => {
  await page.addInitScript((id) => {
    localStorage.setItem("aiscast.token", JSON.stringify({ claims: { sub: id.slice(8) } }));
  }, setupId);
  await page.goto("/ais/stations");
  const field = page.getByRole("searchbox", { name: "Search stations" });
  await expect(field).toHaveValue("");
  await expect(page.getByRole("link", { name: "Check my saved station" })).toHaveAttribute("href", setupUrl);
  await field.fill("ak1.do-not-share");
  await field.press("Enter");
  await expect(page.getByText("No stations match.")).toBeVisible();
  await field.fill(setupId.slice(0, -1));
  await expect(page.getByText("This isn’t a valid station ID.")).toBeVisible();
  await field.fill(setupId.replace("ed25519", "ed25518"));
  await expect(page.getByText("This isn’t a valid station ID.")).toBeVisible();
  await expect(page.getByRole("link", { name: /Check (my saved station|reception)/ })).toHaveCount(0);
  await field.fill(setupId);
  await expect(page.getByText(/isn’t listed yet/)).toBeVisible();
  await expect(page.getByRole("link", { name: "Check reception" })).toHaveAttribute("href", setupUrl);
  await field.press("Escape");
  await expect(page.getByText("Data feeds")).toBeVisible();
  await field.fill(setupId);
  await field.press("Enter");
  await expect(page).toHaveURL(new RegExp(setupId + "[?]setup=1$"));
});

test("a stale receipt and rate limiting never confirm a connection", async ({ page }) => {
  let count = 0;
  await page.route("**/v1/stations/*", (route) => {
    if (++count === 1) return route.fulfill({ json: { station: { ...report(100).station, last_age_s: 900 } } });
    return route.fulfill({ status: 429, headers: { "Retry-After": "60" } });
  });
  await page.goto(setupUrl);
  await expect(page.getByText(/No recent reports/)).toBeVisible();
  const again = page.getByRole("button", { name: "Check again" });
  await again.click();
  await expect(page.getByText(/Too many checks/)).toBeVisible();
  await expect(again).toBeDisabled();
  await expect(page.getByText(/Last heard/)).toBeVisible();
});

test("an authenticated position reaches the setup page and station activity", async ({ page, request }) => {
  const sub = "ed25519:" + randomBytes(32).toString("base64url");
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(`/ais/stations/station:${sub}?setup=1`);
  await expect(page.getByText("Waiting for a report from this station")).toBeVisible();
  const response = await request.post(`${API}/v1/receive`, {
    headers: { authorization: "Basic " + Buffer.from("x:" + stationToken(sub)).toString("base64") },
    data: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23",
  });
  expect(response.status()).toBe(200);
  await expect(page.getByText("Open Waters received a new report")).toBeVisible();
  await expect(page.getByText(/Last connection: HTTP/)).toBeVisible();
  await page.getByRole("link", { name: "View station activity" }).click();
  await expect(page.getByText(/^Last heard /)).toBeVisible();
  await page.goto("/ais/stations");
  const field = page.getByRole("searchbox", { name: "Search stations" });
  await field.fill(" station:" + sub + " ");
  await expect(page.locator(`a[href="/ais/stations/station:${sub}"]`)).toBeVisible();
  await expect(page.getByText("Data feeds")).toHaveCount(0);
  await field.fill(sub.slice(-8));
  await expect(page.locator(`a[href="/ais/stations/station:${sub}"]`)).toBeVisible();
  await page.getByRole("button", { name: "Clear search" }).click();
  await expect(page.getByText("Data feeds")).toBeVisible();
});

for (const age of [-30, 12]) {
  test(`receiver age ${age}s confirms on a browser without AbortSignal.any`, async ({ page }) => {
    await page.addInitScript(() => Object.defineProperty(AbortSignal, "any", { value: undefined }));
    let seen = 100;
    await page.route("**/v1/stations/*", (route) =>
      route.fulfill({ json: { station: { ...report(seen++).station, last_age_s: age } } }));
    await page.goto(setupUrl);
    await expect(page.getByText(/Recently active/)).toBeVisible();
    await expect(page.getByRole("option", { name: "WebSocket" })).toHaveCount(0);
    await page.getByRole("button", { name: "Check again" }).click();
    await expect(page.getByText("Open Waters received a new report")).toBeVisible();
  });
}

test("advancing buffered reports and impossible future times do not confirm", async ({ page }) => {
  let seen = 100;
  await page.route("**/v1/stations/*", (route) => {
    const age = seen === 100 ? 900 : seen === 101 ? 45 : -31;
    return route.fulfill({ json: { station: { ...report(seen++).station, last_age_s: age } } });
  });
  await page.goto(setupUrl);
  await expect(page.getByText(/No recent reports/)).toBeVisible();
  const again = page.getByRole("button", { name: "Check again" });
  await again.click();
  await expect(page.getByText(/Recently active/)).toBeVisible();
  await again.click();
  await expect(page.getByText(/couldn’t check/)).toBeVisible();
});

test("a stalled check times out and lets the operator retry", async ({ page }) => {
  await page.route("**/v1/stations/*", () => {});
  await page.goto(setupUrl);
  await expect(page.getByText(/couldn’t check/)).toBeVisible({ timeout: 15000 });
  await expect(page.getByRole("button", { name: "Check again" })).toBeEnabled();
});
