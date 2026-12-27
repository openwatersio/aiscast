import { useEffect, useState } from "react";
import { askNearbyStations, type NearbyStation } from "./slackwater";

/**
 * The Slackwater stations to link from a vessel's card. A server render brings them (`given`); a
 * page opened inside the app brings none, so they are asked of the Worker by the vessel's position
 * (routes/slackwater-nearby.ts). Keep the card mounted while the next cell loads.
 */
export function useNearbyStations(mmsi: number, given: NearbyStation[] | undefined, original: string | undefined, cell: string | undefined) {
  const initial = original === cell ? given : undefined;
  const path = initial ? undefined : cell;
  const [asked, setAsked] = useState<{ mmsi: number; stations: NearbyStation[] }>();
  useEffect(() => {
    if (!path) {
      setAsked(undefined);
      return;
    }
    let current = true;
    void askNearbyStations(path).then((stations) => {
      if (current) setAsked({ mmsi, stations });
    });
    return () => {
      current = false;
    };
  }, [mmsi, path]);
  if (!path) return initial;
  // Don't carry the previous vessel's links into a different vessel's card.
  return asked?.mmsi === mmsi ? asked.stations : given;
}
