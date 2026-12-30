import { Check, MapPin, Maximize, Pause, Play, Share } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { data, Link } from "react-router";
import { PageTitle, Panel } from "../components/Panel";
import { RouteError, routeErrorMeta } from "../components/RouteError";
import { ActionButton, ActionRow } from "../components/ui/ActionButton";
import { List, ListRow } from "../components/ui/List";
import { vesselPath } from "../lib/ais";
import { cases, slug, track } from "../lib/incidents.server";
import { useLive } from "../lib/live";
import { pageMeta, SITE } from "../lib/meta";
import { shareLink } from "../lib/share";
import type { Route } from "./+types/incidents";

const index = "/incidents/";
const summary = "These are the marine incidents we’ve tracked.";

export function loader({ params }: Route.LoaderArgs) {
  if (!params.slug) {
    return {
      path: index,
      title: "Marine incidents",
      description: summary,
      rows: cases
        .map((c) => ({ path: index + slug(c) + "/", title: c.name + " " + c.event, place: c.place, date: c.date }))
        .sort((a, b) => b.date.localeCompare(a.date)),
    };
  }
  const ship = cases.find((c) => slug(c) === params.slug);
  if (!ship) throw data("No such incident", { status: 404 });
  const { positions, ...details } = ship;
  const reportIndex = positions.findIndex(([utc]) => utc === ship.marker.report);
  if (reportIndex < 0) throw new Error("Missing incident report for " + ship.name);
  const [, , x, y] = positions[reportIndex]!;
  const times = positions.map(([utc]) => Date.parse((utc.includes("T") ? utc : ship.date + "T" + utc) + "Z"));
  return {
    title: ship.name + " " + ship.event,
    path: index + slug(ship) + "/",
    description: ship.story,
    incident: {
      ...details,
      reportIndex,
      pin: ship.marker.location ?? ([x, y] as [number, number]),
      urlTrack: track(ship),
      times,
      coords: positions.map(([, , x, y]): [number, number] => [x, y]),
      speeds: positions.map(([, speed]) => speed),
      breaks: times.flatMap((time, i) => (i && (time - times[i - 1]! > 600000 || positions[i]![0] === ship.breakBefore) ? [i] : [])),
    },
  };
}

export const meta: Route.MetaFunction = ({ loaderData, error }) =>
  loaderData
    ? pageMeta({ title: loaderData.title + " | Open Waters AIS", description: loaderData.description, path: loaderData.path })
    : routeErrorMeta(error);

export function ErrorBoundary({ error }: Route.ErrorBoundaryProps) {
  return <RouteError error={error} />;
}

export default function Incidents({ loaderData }: Route.ComponentProps) {
  const { title, rows, incident, path } = loaderData;
  if (incident) return <Replay key={path} ship={incident} title={title} path={path} />;
  return (
    <Panel back="/vessels" title={title}>
      <PageTitle>{title}</PageTitle>
      <p className="my-3 text-body text-fg-secondary">{summary}</p>
      <List>
        {rows.map((row) => (
          <ListRow key={row.path} to={row.path} title={row.title} subtitle={row.place} trailing={row.date} />
        ))}
      </List>
    </Panel>
  );
}

type Incident = NonNullable<Route.ComponentProps["loaderData"]["incident"]>;

function Replay({ ship, title, path }: { ship: Incident; title: string; path: string }) {
  const live = useLive();
  const [step, setStep] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [copied, setCopied] = useState(false);
  const last = ship.times.length - 1;
  const time = ship.times[step]!;
  const [lon, lat] = ship.coords[step]!;
  const showIncident = useCallback(() => {
    setPlaying(false);
    setStep(ship.reportIndex);
    live?.ctl.scrubTo(ship.times[ship.reportIndex]!);
    live?.ctl.flyToPoint([ship.pin[1], ship.pin[0]], 15);
  }, [live, ship]);

  useEffect(() => {
    if (!live) return;
    const { ctl } = live;
    ctl.setFocus(undefined);
    ctl.setTrack(ship.coords, ship.times, false, new Set(ship.breaks));
    ctl.fitTrack(ship.pin);
    const removePin = ctl.markIncident(ship.pin, ship.marker.label, showIncident);
    return () => {
      removePin();
      ctl.scrubTo(null);
      ctl.setTrack([], [], true);
    };
  }, [live, ship, showIncident]);
  useEffect(() => {
    live?.ctl.scrubTo(time);
  }, [live, time, ship]);
  useEffect(() => {
    if (!playing) return;
    if (step === last) {
      setPlaying(false);
      return;
    }
    const timer = setTimeout(() => setStep(step + 1), 1000);
    return () => clearTimeout(timer);
  }, [step, playing, last]);

  async function share() {
    const url = SITE + path;
    try {
      setCopied((await shareLink({ title, url })) === "copied");
    } catch {
      window.prompt("Copy incident link", url);
    }
  }

  return (
    <Panel back={index} title={title}>
      <PageTitle>{title}</PageTitle>
      <p className="mt-1 text-subhead text-fg-secondary">
        {ship.place} · {ship.date}
      </p>
      <ActionRow>
        <ActionButton
          icon={playing ? Pause : Play}
          label={playing ? "Pause" : "Play"}
          onClick={() => {
            if (step === last) setStep(0);
            setPlaying(!playing);
          }}
        />
        <ActionButton icon={Maximize} label="Fit track" onClick={() => live?.ctl.fitTrack(ship.pin)} />
        <ActionButton icon={copied ? Check : Share} label={copied ? "Copied" : "Share"} onClick={() => void share()} />
      </ActionRow>
      <div className="mt-4 text-subhead tabular-nums">
        <output>
          {new Date(time).toISOString().slice(0, 19).replace("T", " ")} UTC · {ship.speeds[step]!.toFixed(1)} kn
        </output>
        <input
          type="range"
          className="block h-9 w-full accent-accent"
          aria-label="AIS report"
          min={0}
          max={last}
          value={step}
          onChange={(e) => {
            setPlaying(false);
            setStep(e.currentTarget.valueAsNumber);
          }}
        />
        <p className="text-footnote text-fg-muted">
          {step + 1} / {last + 1} · {lat.toFixed(4)}° N · {Math.abs(lon).toFixed(4)}° {lon < 0 ? "W" : "E"}
        </p>
      </div>
      <div className="mt-3 rounded-xl bg-surface-tile p-3 text-subhead">
        <button type="button" className="flex items-center gap-2 font-semibold text-accent" onClick={showIncident}>
          <MapPin aria-hidden className="size-4 text-coral-500" /> Show {ship.marker.label}
        </button>
        <p className="mt-1">{ship.marker.note} {ship.marker.source && <a href={ship.marker.source}>Location source</a>}</p>
      </div>
      <div className="mt-4 space-y-3 text-body">
        <p>
          {ship.story} <a href={ship.url}>{ship.source}</a>
        </p>
        <p>{ship.gap}</p>
        <p className="text-footnote text-fg-muted">The amber dot advances one report per second. Other traffic on the map is live.</p>
        <Link className="block" to={vesselPath(ship.id, ship.name)}>
          {ship.name} · MMSI {ship.id}
        </Link>
        <a className="block" href={ship.urlTrack}>
          Track GeoJSON
        </a>
        <p className="text-footnote text-fg-muted">
          <a href="https://openwaters.io/ais/">Open Waters AIS</a>.{" "}
          {ship.barentsWatch ? (
            "Data delivered by BarentsWatch. Contains data under the Norwegian licence for Open Government data (NLOD) distributed by the Norwegian Coastal Administration."
          ) : ship.volunteer ? (
            "Every position in this replay was heard by a volunteer receiver, and is public domain (CC0 1.0)."
          ) : (
            <>
              <a href="https://www.aishub.net">AISHub</a> and aisstream.io.
            </>
          )}
        </p>
      </div>
    </Panel>
  );
}
