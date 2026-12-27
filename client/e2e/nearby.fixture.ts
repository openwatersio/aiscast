import { createElement } from "react";
import { createRoot } from "react-dom/client";
import { useNearbyStations } from "../app/lib/useNearbyStations";

const root = createRoot(document.body);
const initial = [{ kind: "tide" as const, url: "https://openwaters.io/tides/en/us/wa/seattle/", name: "Seattle" }];

function Probe({ id, cell }: { id: number; cell: string }) {
  const stations = useNearbyStations(id, id === 1 ? initial : undefined, "/original", cell);
  return createElement("div", { "data-cell": cell }, stations?.[0]?.name ?? "none");
}

window.addEventListener("move-vessel", (event) => {
  root.render(createElement(Probe, (event as CustomEvent).detail));
});
