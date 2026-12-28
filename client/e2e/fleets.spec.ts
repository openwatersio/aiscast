import { vesselPath } from "../app/lib/ais";
import { API, heardFerry } from "./data";
import { expect, test } from "./fixtures";

test("fleets open from the map's menu, list their vessels, and open one on the map", async ({ page }) => {
  // Koru answers; every other vessel is one the network has never heard.
  await page.route(`${API}/v1/vessels/*`, (route) => {
    const mmsi = Number(new URL(route.request().url()).pathname.split("/").pop());
    return mmsi === 319225400
      ? route.fulfill({
          headers: { "access-control-allow-origin": "*" },
          json: {
            type: "Feature",
            id: mmsi,
            geometry: { type: "Point", coordinates: [7.4, 43.7] },
            properties: { mmsi, name: "KORU", seen: new Date().toISOString(), source: "aishub" },
          },
        })
      : route.fulfill({ status: 404, json: {}, headers: { "access-control-allow-origin": "*" } });
  });
  await page.route("**/ais/vessels/media/*", (route) =>
    route.fulfill({
      json: {
        photos: route.request().url().endsWith("/9857298")
          ? [{ thumb: "https://images.example.test/koru.svg", width: 800, height: 450, page: "https://commons.wikimedia.org/wiki/File:Koru.jpg", artist: "Yacht photographer", license: "CC BY-SA 4.0" }]
          : [],
        links: {},
      },
    }),
  );
  await page.route("https://images.example.test/*", (route) =>
    route.fulfill({ contentType: "image/svg+xml", body: '<svg xmlns="http://www.w3.org/2000/svg" width="800" height="450"><rect width="800" height="450" fill="#c5dbe5"/></svg>' }),
  );

  await page.goto("/ais/vessels");
  await page.getByRole("navigation", { name: "Browse" }).getByRole("link", { name: /Fleets/ }).click();
  await expect(page).toHaveURL(/\/ais\/fleets$/);
  // Groups nest: Superyachts holds the tech billionaires' yachts.
  const superyachts = page.getByRole("link", { name: /^Superyachts/ });
  await expect(superyachts).toContainText("3 fleets");
  await superyachts.click();
  await expect(page).toHaveURL(/\/ais\/fleets\/superyachts$/);
  // A group's cover is its first fleet's, and carries the photo's credit.
  const group = page.getByRole("link", { name: /Tech billionaires/ });
  await expect(group).toContainText("2 fleets");
  await group.click();
  await expect(page).toHaveURL(/\/ais\/fleets\/superyachts\/tech-billionaires$/);
  // The credit sits beside the card's link, so a tap opens it rather than the fleet.
  const card = page.getByRole("link", { name: /Sailing yachts/ }).locator("..");
  await expect(card).toContainText("© Yacht photographer · CC BY-SA 4.0");
  // It shows as a © until it is pointed at or focused, then opens to the whole of it.
  const credit = card.locator('[class*="group/credit"]');
  expect((await credit.boundingBox())!.width).toBeLessThan(40);
  await credit.focus();
  await expect.poll(async () => (await credit.boundingBox())!.width).toBeGreaterThan(120);
  await expect(page).toHaveURL(/\/ais\/fleets\/superyachts\/tech-billionaires$/);
  await page.getByRole("link", { name: /Sailing yachts/ }).click();
  await expect(page).toHaveURL(/\/ais\/fleets\/superyachts\/tech-billionaires\/sailing$/);
  await expect(page.getByRole("heading", { level: 1 })).toHaveText("Sailing yachts");
  // The one yacht heard is framed beside the panel, not under it.
  const panelRight = await page.getByRole("region", { name: "Panel" }).evaluate((el) => el.getBoundingClientRect().right);
  await expect
    .poll(() => page.evaluate(() => (window.aiscastMap!.isMoving() ? -1 : window.aiscastMap!.project([7.4, 43.7]).x)))
    .toBeGreaterThan(panelRight);
  await expect(page.getByRole("link", { name: "Ownership history" })).toHaveCount(4);
  // A vessel's photo carries its credit too, which opens on focus as a tap gives it.
  const koruCredit = page.locator("li", { has: page.getByRole("heading", { name: /^Koru/ }) }).locator('[class*="group/credit"]');
  await expect(koruCredit).toContainText("Yacht photographer · CC BY-SA 4.0");
  await koruCredit.focus();
  await expect.poll(async () => (await koruCredit.boundingBox())!.width).toBeGreaterThan(120);
  // An unconfirmed identity is listed, but not as a link into the map.
  await expect(page.getByText("Rán VII")).toBeVisible();
  await expect(page.getByRole("link", { name: /Rán VII/ })).toHaveCount(0);
  // The most recently heard lead, so Koru, the only one heard, comes first.
  await expect(page.locator("[data-sheet-scroll] li h3").first()).toHaveText(/^Koru/);
  await page.getByRole("link", { name: /^Koru/ }).click();
  await expect(page).toHaveURL(/\/ais\/vessels\/319225400/);
  // Back from the vessel returns to the fleet, and back from the fleet to its group.
  await page.goBack();
  await page.getByRole("link", { name: "Back" }).click();
  await expect(page).toHaveURL(/\/ais\/fleets\/superyachts\/tech-billionaires(#|$)/);
});

test("a fleet vessel whose report has no name links its bare MMSI, and one never heard keeps the fleet's name", async ({ page }) => {
  // Carnival Adventure answers with a position but no name; every other vessel is unheard.
  await page.route(`${API}/v1/vessels/*`, (route) => {
    const mmsi = Number(new URL(route.request().url()).pathname.split("/").pop());
    return mmsi === 311001595
      ? route.fulfill({
          headers: { "access-control-allow-origin": "*" },
          json: { type: "Feature", id: mmsi, geometry: { type: "Point", coordinates: [-80, 25] }, properties: { mmsi, seen: new Date().toISOString(), source: "aishub" } },
        })
      : route.fulfill({ status: 404, json: {}, headers: { "access-control-allow-origin": "*" } });
  });
  await page.route("**/ais/vessels/media/*", (route) => route.fulfill({ json: { photos: [], links: {} } }));
  // Both answers in before either link is read, so neither assertion passes on the server's render alone.
  const answered = Promise.all([311001595, 354842000].map((m) => page.waitForResponse((r) => r.url().endsWith(`/v1/vessels/${m}`))));
  await page.goto("/ais/fleets/cruise-ships/carnival");
  await answered;
  await expect(page.getByRole("link", { name: "Carnival Adventure" })).toHaveAttribute("href", "/ais/vessels/311001595");
  await expect(page.getByRole("link", { name: "Carnival Breeze" })).toHaveAttribute("href", "/ais/vessels/354842000-carnival-breeze");
});

test("a position from days ago shows its own age, however fresh the vessel's static data", async ({ page }) => {
  const mmsi = 311001595;
  await page.route(`${API}/v1/vessels/*`, (route) =>
    route.request().url().endsWith(`/${mmsi}`)
      ? route.fulfill({
          headers: { "access-control-allow-origin": "*" },
          json: {
            type: "Feature",
            id: mmsi,
            geometry: { type: "Point", coordinates: [-80, 25] },
            properties: { mmsi, position_at: new Date(Date.now() - 9 * 86400_000).toISOString(), seen: new Date().toISOString(), source: "barentswatch", station: "barentswatch/satellite", msg_type: "ShipStaticData" },
          },
        })
      : route.fulfill({ status: 404, json: {}, headers: { "access-control-allow-origin": "*" } }),
  );
  await page.route("**/ais/vessels/media/*", (route) => route.fulfill({ json: { photos: [], links: {} } }));
  await page.goto("/ais/fleets/cruise-ships/carnival");
  const card = page.locator("li", { has: page.getByRole("link", { name: "Carnival Adventure" }) }).last();
  await expect(card).toContainText("9d ago");
  await page.getByRole("link", { name: "Carnival Adventure" }).click();
  await expect(page).toHaveURL(new RegExp(`/ais/vessels/${mmsi}`));
  await expect(page.getByText("9 days ago")).toBeVisible();
});

test("ferry fleets reject a reused radio and unrelated ferry membership cards", async ({ page }) => {
  await page.route(`${API}/v1/vessels/366929710`, (route) => route.fulfill({
    headers: { "access-control-allow-origin": "*" },
    json: { type: "Feature", id: 366929710, geometry: { type: "Point", coordinates: [-123.43, 48.12] }, properties: { mmsi: 366929710, name: "SEA CHIEF", imo: 9876543, kind: "vessel", type: 52, seen: new Date().toISOString(), source: "aishub" } },
  }));
  await page.route("**/ais/vessels/media/*", (route) => route.fulfill({ json: { photos: [], links: {} } }));
  const report = page.waitForResponse((response) => response.url().endsWith("/v1/vessels/366929710"));
  await page.goto("/ais/fleets/ferries/black-ball");
  await report;
  await expect(page.getByRole("heading", { name: "Coho", exact: true })).toBeVisible();
  await expect(page.getByRole("link", { name: "Coho", exact: true })).toHaveCount(0);

  await page.route("**/ais/vessels/fleets/366929710", (route) => route.fulfill({ json: {
    cards: [
      { path: "/fleets/ferries/bc-ferries", title: "BC Ferries", summary: "Wrong operator", count: "39 vessels" },
      { path: "/fleets/ferries/black-ball", title: "Black Ball Ferry Line", summary: "Current operator", count: "1 vessel" },
    ], photos: {},
  } }));
  // The server-rendered record remains the local server's Coho, independent of the browser mock above.
  const { mmsi, name } = await heardFerry();
  await page.goto(`/ais${vesselPath(mmsi, name)}`);
  await expect(page.locator('a[href="/ais/fleets/ferries/black-ball"]')).toHaveCount(1);
  await expect(page.locator('a[href="/ais/fleets/ferries/bc-ferries"]')).toHaveCount(0);
});
