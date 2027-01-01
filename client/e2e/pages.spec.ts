import { readFileSync } from "node:fs";
import type { APIRequestContext, Page, Route } from "@playwright/test";
import { vesselPath, vesselSlug } from "../app/lib/ais";
import { TIDES_API } from "../app/lib/slackwater";
import { heardFerry, heardGear, namedVessel } from "./data";
import { expect, test } from "./fixtures";

// With scripts off, whatever the page shows came from the Worker's render.
test.use({ javaScriptEnabled: false });

/** An MMSI in no country's range, so no vessel has it. */
const UNHEARD = 100000001;

for (const [label, findVessel] of [["a vessel", namedVessel], ["a ferry", heardFerry]] as const) {
  test(`${label} page renders the vessel, with its name in the head`, async ({ page, request }) => {
    const { mmsi, name } = await findVessel();
    const path = `/ais${vesselPath(mmsi, name)}`;
    // The vessel may have an explicit ferry identity in its synced particulars. A long name
    // gives up the site name, then the class, to keep the title under 70 characters.
    const title = new RegExp(
      `^${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(?:(?: ferry tracker|, [a-z ]+: live AIS position)(?: \\| Open Waters AIS)?| live AIS position)?$`,
    );

    const res = await page.goto(path);
    expect(res?.status()).toBe(200);
    await expect(page).toHaveTitle(title);
    expect((await page.title()).length).toBeLessThan(70);
    await expect(page.locator('link[rel="canonical"]')).toHaveAttribute("href", `https://openwaters.io${path}`);
    await expect(page.locator('meta[property="og:title"]')).toHaveAttribute("content", title);
    const description = await page.locator('meta[name="description"]').getAttribute("content");
    expect(description).toContain(`${name} is a`);
    expect(description).toContain(`MMSI ${mmsi}`);
    expect(description).not.toMatch(/Slackwater|slackwater/);
    await expect(page.locator('meta[name="robots"]')).toHaveCount(0);
    const ld = JSON.parse((await page.locator('script[type="application/ld+json"]').textContent()) ?? "");
    expect(ld).toMatchObject({
      "@type": "Vehicle",
      name,
      url: `https://openwaters.io${path}`,
      identifier: expect.arrayContaining([{ "@type": "PropertyValue", propertyID: "MMSI", value: String(mmsi) }]),
    });
    // Its photo when Wikimedia has one, else its card.
    const image = await page.locator('meta[property="og:image"]').getAttribute("content");
    expect(image === `https://openwaters.io/ais/vessels/${mmsi}.png` || image?.startsWith("https://thumb.wikimedia.org/") || image?.startsWith("https://upload.wikimedia.org/")).toBe(true);
    await expectCard(request, `/ais/vessels/${mmsi}.png`);
    // One heading, the vessel's, in sight: not a fallback with the vessel hidden behind it.
    await expect(page.getByRole("heading", { level: 1, includeHidden: true })).toHaveText([name]);
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
    // A plain card, the tides near the vessel when there are any, with no pitch to the reader.
    await expect(page.getByText(/Riding this ferry|Heading out on the water/)).toHaveCount(0);
    if (label === "a ferry") {
      await page.setViewportSize({ width: 390, height: 844 });
      await expect(page.getByRole("complementary", { name: "Slackwater" })).toBeVisible();
      const link = page.getByRole("link", { name: "Get Slackwater", exact: true });
      await expect(link).toHaveCount(1);
      await expect(link).toHaveAttribute("href", "https://slackwater.xyz/?ref=ais-ferry");
      await expect(link).toHaveAttribute("target", "_blank");
      await expect(link).toHaveAttribute("rel", "noopener noreferrer");
      const card = await page.getByRole("complementary", { name: "Slackwater" }).boundingBox();
      expect(card!.x).toBeGreaterThanOrEqual(0);
      expect(card!.x + card!.width).toBeLessThanOrEqual(390);
      expect((await link.boundingBox())!.height).toBeGreaterThanOrEqual(44);
    } else {
      // The Worker's render carries the link, so a crawler reaching any vessel page reaches Slackwater.
      // The named vessel can itself be a ferry, so either context is its own.
      await expect(page.getByRole("link", { name: "Get Slackwater", exact: true }))
        .toHaveAttribute("href", /^https:\/\/slackwater\.xyz\/\?ref=ais-(ferry|vessel)$/);
    }
  });
}

test.describe("Slackwater handoff", () => {
  test.use({ javaScriptEnabled: true });

  test("click, keyboard and middle-click each count once and preserve the ferry page", async ({ page, context }) => {
    const events: unknown[][] = [];
    await page.exposeFunction("recordHandoff", (...args: unknown[]) => events.push(args));
    await context.route("https://plausible.io/js/script.tagged-events.js", (route) => route.fulfill({
      contentType: "application/javascript",
      body: "window.startPlausible=()=>{const q=window.plausible?.q||[];window.plausible=(...args)=>window.recordHandoff(...args);q.forEach(args=>window.plausible(...args))};",
    }));
    await context.route("https://slackwater.xyz/**", (route) => route.fulfill({ contentType: "text/html", body: "<title>Slackwater test destination</title>" }));
    const { mmsi, name } = await heardFerry();
    const path = `/ais${vesselPath(mmsi, name)}#map=12/48.12/-123.43`;
    await page.goto(path);
    await page.waitForFunction(() => Boolean(window.aiscastMap));
    const link = page.getByRole("link", { name: "Get Slackwater", exact: true });
    const activations = [() => link.click(), () => link.press("Enter"), () => link.click({ button: "middle" })];
    for (const [index, activate] of activations.entries()) {
      const destination = context.waitForEvent("request", { predicate: (request) => request.url() === "https://slackwater.xyz/?ref=ais-ferry" });
      await activate();
      expect((await destination).headers().referer).toBeUndefined();
      expect(new URL(page.url()).pathname + new URL(page.url()).hash).toBe(path);
      // The first click must survive in the inline queue before the analytics script initializes.
      if (index === 0) await page.evaluate("window.startPlausible()");
    }
    await expect.poll(() => events).toEqual(Array.from({ length: 3 }, () => ["slackwater_handoff", { props: { context: "ferry" } }]));
  });
});

test.describe("Slackwater tide widget", () => {
  test.use({ javaScriptEnabled: true });
  // A route still fetching the tides API when a test ends throws "Test ended", which Playwright
  // counts as an error in the run though every test passed.
  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: "ignoreErrors" });
  });

  // The ferry's synthetic position is beside Port Angeles, a NOAA tide station the tides API
  // predicts, so the fixture station index (e2e/stations-worker) gives its page a station to draw.
  async function openFerry(page: Page) {
    const errors: string[] = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const { mmsi, name } = await heardFerry();
    await page.goto(`/ais${vesselPath(mmsi, name)}`);
    const card = page.getByRole("complementary", { name: "Slackwater" });
    await expect(card.getByRole("heading", { name: "Tides nearby" })).toBeVisible();
    await expect(card.locator("details").filter({ hasText: "Location credits" })).toContainText("GeoNames");
    await expect(card.getByRole("link", { name: "Browse current stations in Washington, United States" }))
      .toHaveAttribute("href", "https://openwaters.io/currents/en/us/wa/");
    return { card, errors };
  }

  test("draws the nearest tide with its credit, above the station links", async ({ page }) => {
    await page.route(`${TIDES_API}/**`, (route) => route.continue());
    const { card, errors } = await openFerry(page);
    await expect(card.getByRole("img")).toBeVisible({ timeout: 15_000 });
    // The credit closes the card, folded: its paragraph is no longer under the curve.
    await expect(card.locator("figcaption")).toBeHidden();
    const sources = card.locator("details").filter({ has: page.locator("summary", { hasText: "Data sources" }) });
    await expect(sources).toHaveCount(1);
    await expect(sources.getByText(/Slackwater database/)).toBeHidden();
    await sources.locator("summary").click();
    await expect(sources.getByText(/Slackwater database/)).toBeVisible();
    // Last in the card, under the links.
    expect(await sources.evaluate((el) => el.nextElementSibling === null)).toBe(true);
    await expect(card.getByRole("link", { name: /^Tides: / }).first()).toBeVisible();
    // A click on the curve opens the station page the first station link names. The link that
    // takes it is out of the accessibility tree, so the station's own link stays the one way there.
    const station = await card.getByRole("link", { name: /^Tides: / }).first().getAttribute("href");
    await expect(card.getByRole("link", { name: /Slackwater database/ })).toHaveCount(0);
    await page.context().route("https://openwaters.io/**", (route) => route.fulfill({ contentType: "text/html", body: "<title>Station</title>" }));
    const opened = page.context().waitForEvent("page");
    // A real click at the curve's middle, which the link laid over it has to catch. The card sits
    // below the vessel's photos in the panel, so the curve is scrolled into view first.
    await card.getByRole("img").scrollIntoViewIfNeeded();
    const curve = (await card.getByRole("img").boundingBox())!;
    await page.mouse.click(curve.x + curve.width / 2, curve.y + curve.height / 2);
    expect((await opened).url()).toBe(station);
    expect(errors).toEqual([]);
  });

  for (const [failure, answer] of [
    ["the tides API can't be reached", (route: Route) => route.abort()],
    ["the tides API fails", (route: Route) => route.fulfill({ status: 500, json: { message: "Internal error" } })],
    ["predictions come without their credit", async (route: Route) => {
      const res = await route.fetch();
      const body = await res.json();
      if (body?.station) delete body.station.attribution;
      await route.fulfill({ response: res, json: body });
    }],
    // The curve answers and the highs and lows hang, so only the widget's wait can end it.
    ["the highs and lows never come", (route: Route) => (route.request().url().includes("/extremes") ? undefined : route.continue())],
  ] as const) {
    test(`leaves only the station links when ${failure}`, async ({ page }) => {
      await page.route(`${TIDES_API}/**`, answer);
      const { card, errors } = await openFerry(page);
      // Gone once its queries settle, or the widget stops waiting, with none of the API's words on the page.
      await expect(card.locator("[aria-busy], figure")).toHaveCount(0, { timeout: 25_000 });
      await expect(card).not.toContainText(/Internal error|Failed to fetch|Load failed|predictions/i);
      // No curve, so no credit for one.
      await expect(card.getByText("Data sources")).toHaveCount(0);
      // An uncredited curve draws no figure, so the curve itself must be gone too.
      await expect(card.getByRole("img")).toHaveCount(0);
      await expect(card.getByRole("link", { name: /^Tides: / }).first()).toBeVisible();
      await expect(card.getByRole("link", { name: "Get Slackwater", exact: true })).toBeVisible();
      expect(errors).toEqual([]);
    });
  }
});

test("a vessel's address without its name, or with another, redirects to the canonical one", async ({ request }) => {
  const { mmsi, name } = await namedVessel();
  for (const path of [`/ais/vessels/${mmsi}`, `/ais/vessels/${mmsi}-not-its-name`]) {
    const res = await request.get(path, { maxRedirects: 0 });
    expect(res.status(), path).toBe(301);
    expect(new URL(res.headers().location!, res.url()).pathname, path).toBe(`/ais${vesselPath(mmsi, name)}`);
  }
});

test("gear's address carries no name, and its page asks not to be indexed", async ({ page, request }) => {
  const { mmsi, name } = await heardGear();
  // A net buoy's name is its serial and battery level, so the address leaves it out.
  const named = `/ais/vessels/${mmsi}-${vesselSlug(name)}`;
  const res = await request.get(named, { maxRedirects: 0 });
  expect(res.status(), named).toBe(301);
  expect(new URL(res.headers().location!, res.url()).pathname).toBe(`/ais/vessels/${mmsi}`);

  const doc = await page.goto(`/ais/vessels/${mmsi}`);
  expect(doc?.status()).toBe(200);
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute("href", `https://openwaters.io/ais/vessels/${mmsi}`);
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", "noindex, follow");
  // The 10 m square it reports is a placeholder, so the page draws no hull for it.
  await expect(page.getByText("Fishing gear").first()).toBeVisible();
  await expect(page.getByText("AIS antenna position")).toHaveCount(0);
  await expect(page.getByText("Dimensions", { exact: true })).toHaveCount(0);
  // Nothing a vessel's page offers that gear has not got: photos, a heading, a status, a boat to own.
  await expect(page.getByText("Share your photo of this vessel")).toHaveCount(0);
  await expect(page.getByText("Add photo")).toHaveCount(0);
  await expect(page.getByText("Drift", { exact: true })).toBeVisible();
  await expect(page.getByText("Heading", { exact: true })).toHaveCount(0);
  await expect(page.getByText("Is this your boat?")).toHaveCount(0);
  await expect(page.getByRole("complementary", { name: "Slackwater" })).toHaveCount(0);
  await expect(page.locator('script[type="application/ld+json"]')).toHaveCount(0);
  // With no photo to float over, the bar stands on the page and the title starts below it.
  await expect(page.locator("[data-over-photo]")).toHaveCount(0);
  const close = await page.getByRole("link", { name: "Close" }).boundingBox();
  const title = await page.getByRole("heading", { level: 1 }).boundingBox();
  expect(title!.y, "the title starts below the bar's buttons").toBeGreaterThanOrEqual(close!.y + close!.height);
});

test("a vessel the network has never heard is a 404 that asks not to be indexed", async ({ page }) => {
  const res = await page.goto(`/ais/vessels/${UNHEARD}`);
  expect(res?.status()).toBe(404);
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", "noindex, follow");
  await expect(page.locator('link[rel="canonical"]')).toHaveCount(0);
  await expect(page.getByRole("heading", { level: 1 })).toHaveText(`MMSI ${UNHEARD}`);
  await expect(page.getByText("The network has never heard this vessel.")).toBeVisible();
});

test("a fleet links its vessels by their canonical address before any report is in", async ({ page }) => {
  await page.goto("/ais/fleets/cruise-ships/carnival");
  await expect(page.getByRole("link", { name: "Carnival Adventure" })).toHaveAttribute("href", "/ais/vessels/311001595-carnival-adventure");
});

test("a fleet that does not exist is a 404 in the app, asking not to be indexed", async ({ page }) => {
  const res = await page.goto("/ais/fleets/nope");
  expect(res?.status()).toBe(404);
  await expect(page.getByText("There is nothing at this address.")).toBeVisible();
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", /noindex/);
});

test("the IndexNow key is served where the server's submissions say it is", async ({ request }) => {
  const key = /indexNowKey\s*=\s*"([0-9a-f]{32})"/.exec(readFileSync(new URL("../../server/indexnow.go", import.meta.url), "utf8"))?.[1];
  expect(key).toBeDefined();
  const res = await request.get(`/ais/vessels/${key}.txt`);
  expect(res.status()).toBe(200);
  expect((await res.text()).trim()).toBe(key);
});

test("an address that is not a vessel is a 404", async ({ page }) => {
  const res = await page.goto("/ais/vessels/not-a-vessel");
  expect(res?.status()).toBe(404);
  await expect(page).toHaveTitle("Not found | Open Waters AIS");
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", "noindex, follow");
});

test("the network and station list pages share their own cards", async ({ page, request }) => {
  for (const name of ["network", "stations"]) {
    await page.goto(`/ais/${name}`);
    await expect(page.locator('meta[property="og:image"]')).toHaveAttribute("content", `https://openwaters.io/ais/${name}.png`);
    await expectCard(request, `/ais/${name}.png`);
  }
});

test("a station page renders the station, with its id in the head", async ({ page, request }) => {
  const res = await page.goto("/ais/stations/digitraffic");
  expect(res?.status()).toBe(200);
  await expect(page).toHaveTitle("Digitraffic (Finland) receiving station | Open Waters AIS");
  await expect(page.locator('link[rel="canonical"]')).toHaveAttribute("href", "https://openwaters.io/ais/stations/digitraffic");
  // Without ClickHouse, as this server runs, the station has no vessel counts, so its messages alone.
  await expect(page.locator('meta[name="description"]')).toHaveAttribute("content", /^AIS receiving station Digitraffic \(Finland\): ([\d,]+ vessels? and )?[\d,]+ messages? in 24 hours/);
  await expect(page.locator('meta[name="robots"]')).toHaveCount(0);
  await expect(page.locator('meta[property="og:image"]')).toHaveAttribute("content", "https://openwaters.io/ais/stations/digitraffic.png");
  const card = await request.get("/ais/stations/digitraffic.png");
  expect(card.status()).toBe(200);
  expect(card.headers()["content-type"]).toBe("image/png");
  await expect(page.getByRole("heading", { level: 1 })).toHaveText("Digitraffic (Finland)");
  await expect(page.getByRole("link", { name: /MMSI \d+/ }).first()).toBeVisible();
});

test("station cards asked for at once each render whole", async ({ request }) => {
  // Spellings of one station miss the edge cache together, so each is a render of its own.
  const cards = await Promise.all(["digitraffic", "%64igitraffic", "digi%74raffic"].map((id) => request.get(`/ais/stations/${id}.png`)));
  for (const card of cards) {
    expect(card.status()).toBe(200);
    const png = await card.body();
    expect(png.subarray(1, 4).toString("ascii")).toBe("PNG");
    expect([png.readUInt32BE(16), png.readUInt32BE(20)]).toEqual([1200, 630]);
  }
});

test("a station the network has not heard is a 404 that asks not to be indexed", async ({ page }) => {
  const res = await page.goto("/ais/stations/nowhere/0");
  expect(res?.status()).toBe(404);
  await expect(page.locator('meta[name="robots"]')).toHaveAttribute("content", "noindex, follow");
  await expect(page.getByText("No station with this id has been heard recently.")).toBeVisible();
});

test("the aisstream.io station links its comparison and alternatives pages, even while it is not heard", async ({ page }) => {
  // The e2e server has never heard aisstream, so this is the station as it is after 30 days unheard.
  await page.goto("/ais/stations/aisstream");
  await expect(page.getByRole("link", { name: "Open Waters AIS token" })).toHaveAttribute("href", "https://openwaters.io/ais/token/");
  await expect(page.getByRole("link", { name: "Compare the APIs →" })).toHaveAttribute("href", "https://openwaters.io/ais/vs/aisstream/");
  await expect(page.getByRole("link", { name: "the alternatives" })).toHaveAttribute("href", "https://openwaters.io/ais/alternatives/aisstream/");
  // A feed the e2e server does hear: its page renders whole, without the prompt.
  await page.goto("/ais/stations/digitraffic");
  await expect(page.getByText("Data feed")).toBeVisible();
  await expect(page.getByRole("link", { name: "Compare the APIs →" })).toHaveCount(0);
});

test("the sitemap lists the vessel pages at their canonical addresses", async ({ request }) => {
  const index = await request.get("/ais/sitemap.xml");
  expect(index.status()).toBe(200);
  expect(index.headers()["content-type"]).toMatch(/^application\/xml/);
  const sitemaps = [...(await index.text()).matchAll(/<loc>https:\/\/openwaters\.io(\/ais\/[^<]+)<\/loc>/g)].map((m) => m[1]);
  expect(sitemaps).toContain("/ais/sitemap-pages.xml");
  const vesselsSitemap = sitemaps.find((s) => /^\/ais\/sitemap-vessels-mmsi-[2-7]\d{2,8}\.xml$/.test(s ?? ""));
  expect(vesselsSitemap).toBeTruthy();

  const pages = await (await request.get("/ais/sitemap-pages.xml")).text();
  expect(pages).toContain("<loc>https://openwaters.io/ais/stations/digitraffic</loc>");

  const vessels = await (await request.get(vesselsSitemap!)).text();
  const first = /<loc>https:\/\/openwaters\.io(\/ais\/vessels\/[^<]+)<\/loc><lastmod>/.exec(vessels)?.[1];
  expect(first).toBeTruthy();
  // Listed at the address the page answers at, not one that redirects.
  expect((await request.get(first!, { maxRedirects: 0 })).status()).toBe(200);
  // A prefix the index does not list, though it is an MMSI's digits.
  expect((await request.get("/ais/sitemap-vessels-mmsi-799999999.xml")).status()).toBe(404);
});

test("a page kept at the edge carries no visitor's location but the current one's", async ({ request }) => {
  // The second request is answered from the copy the first left. Were the location kept in
  // it, the Worker would add the reader's beside it. The query is this run's own, so the first
  // is not answered from a copy an earlier run left.
  const path = `/ais/stations/digitraffic?run=${Date.now()}`;
  const tags = async () => ((await (await request.get(path)).text()).match(/name="aiscast-visitor"/g) ?? []).length;
  const first = await tags();
  expect(first).toBeLessThanOrEqual(1);
  expect(await tags()).toBe(first);
});

test("old map, station and explore links redirect to where those pages are now", async ({ request }) => {
  const redirects = {
    "/ais/map": "/ais/vessels",
    "/ais/map?station=digitraffic": "/ais/vessels?station=digitraffic",
    "/ais/vessels?station=digitraffic": "/ais/stations/digitraffic",
    "/ais/explore": "/ais/fleets",
    "/ais/explore/youtube": "/ais/fleets/youtube",
    "/ais/explore/youtube/sailors": "/ais/fleets/youtube/sailors",
    "/ais/explore/youtube/cruisers": "/ais/fleets/youtube/cruisers",
    "/ais/explore/tech-yachts": "/ais/fleets/superyachts/tech-billionaires",
    "/ais/explore/youtube/sailors/": "/ais/fleets/youtube/sailors",
    // A name every object has is not a fleet.
    "/ais/explore/constructor": "/ais/fleets",
  };
  for (const [from, to] of Object.entries(redirects)) {
    const res = await request.get(from, { maxRedirects: 0 });
    expect(res.status(), from).toBe(301);
    const location = new URL(res.headers().location!, res.url());
    expect(location.pathname + location.search, from).toBe(to);
  }
});

/** A card at `path`: a whole 1200×630 PNG. */
async function expectCard(request: APIRequestContext, path: string) {
  const card = await request.get(path);
  expect(card.status(), path).toBe(200);
  const png = await card.body();
  expect(png.subarray(1, 4).toString("ascii")).toBe("PNG");
  expect([png.readUInt32BE(16), png.readUInt32BE(20)]).toEqual([1200, 630]);
}
