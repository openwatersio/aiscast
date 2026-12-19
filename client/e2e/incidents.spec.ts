import { expect, test } from "./fixtures";

test("incidents replay reports on the shared map and clear on return", async ({ page }) => {
  await page.goto("/ais/vessels");
  await page
    .getByRole("navigation", { name: "Browse" })
    .getByRole("link", { name: /Incidents/ })
    .click();
  await page.getByRole("link", { name: /Ambition grounding/ }).click();
  await expect(page).toHaveURL(/\/ais\/incidents\/2026-12-13-ambition\//);
  const positions = () =>
    page.evaluate(() => {
      const source = window.aiscastMap?.getSource<import("maplibre-gl").GeoJSONSource>("track-all");
      const data = source?.serialize().data;
      return data && typeof data !== "string" && data.type === "FeatureCollection" ? data.features.length : 0;
    });
  await expect.poll(positions).toBe(14);
  const slider = page.getByRole("slider", { name: "AIS report" });
  await slider.press("End");
  await expect(page.locator("output")).toContainText("03:41:57 UTC");
  await page.getByRole("button", { name: "Play", exact: true }).click();
  await expect(slider).toHaveValue("1");
  await page.goBack();
  await expect.poll(positions).toBe(0);
  await expect(page.locator(".incident-pin")).toHaveCount(0);
  await page.getByRole("link", { name: /Miro G/ }).click();
  await expect.poll(positions).toBe(3);
  await expect(page.locator("output")).toContainText("2026-11-19");
  await slider.press("End");
  await expect(page.locator("output")).toContainText("2026-11-20");
});

test("the buoy pin jumps to the nearby Woods Hole report and the full track can be restored", async ({ page }) => {
  await page.goto("/ais/incidents/2026-11-23-woods-hole/");
  const pin = page.locator(".incident-pin");
  await expect(pin).toHaveText("Buoy 6");
  await pin.click();
  await expect(page.locator("output")).toContainText("20:09:00 UTC");
  const zoom = () => page.evaluate(() => window.aiscastMap?.getZoom());
  await expect.poll(zoom).toBeGreaterThan(14);
  await page.getByRole("button", { name: "Fit track" }).click();
  await expect.poll(zoom).toBeLessThan(12);
  await expect(pin).toBeInViewport();
});
