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
  await page.getByRole("link", { name: /Miro G/ }).click();
  await expect.poll(positions).toBe(3);
  await expect(page.locator("output")).toContainText("2026-11-19");
  await slider.press("End");
  await expect(page.locator("output")).toContainText("2026-11-20");
});
