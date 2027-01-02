import { useEffect, useRef, useState } from "react";
import { Link } from "react-router";
import { publicApiBase, type Station } from "../lib/api";
import { stationStatus } from "../lib/ais";
import { TOKEN } from "../lib/links";
import { Tile } from "./ui/Section";

// Match maxSkew in server/pipeline.go for receiver timestamps.
const MAX_SKEW_SECONDS = 30;

type Receipt = Pick<Station, "last_seen" | "last_age_s" | "via">;
type Phase = "checking" | "waiting" | "confirmed" | "error" | "limited";

export function StationCheck({ id }: { id: string }) {
  const [phase, setPhase] = useState<Phase>("checking");
  const [receipt, setReceipt] = useState<Receipt>();
  const [busy, setBusy] = useState(false);
  const [copyStatus, setCopyStatus] = useState("");
  const [output, setOutput] = useState("MQTT");
  const check = useRef<() => void>(() => {});

  useEffect(() => {
    const started = Date.now();
    let disposed = false;
    let request: AbortController | undefined;
    let timer: ReturnType<typeof setTimeout>;
    let pending = false;
    let retryAt = 0;
    let baseline: number | undefined;
    let lastCheck = started;
    let confirmed = false;

    async function poll() {
      clearTimeout(timer);
      if (pending || document.hidden || disposed) return;
      if (Date.now() < retryAt) {
        timer = setTimeout(poll, Math.min(2_147_483_647, retryAt - Date.now()));
        return;
      }
      pending = true;
      setBusy(true);
      const controller = new AbortController();
      request = controller;
      const timeout = setTimeout(() => controller.abort(), 10_000);
      const sentAt = Date.now();
      let delay = sentAt - started < 120_000 ? 5000 : 60_000;
      try {
        const res = await fetch(`${publicApiBase()}/v1/stations/${encodeURIComponent(id)}`, {
          cache: "no-store",
          signal: controller.signal,
        });
        if (disposed) return;
        if (res.status === 429) {
          const retry = res.headers.get("Retry-After");
          retryAt = retry && !Number.isFinite(Number(retry)) ? Date.parse(retry) : Date.now() + Number(retry) * 1000;
          if (!(retryAt > Date.now())) retryAt = Date.now() + 60_000;
          delay = retryAt - Date.now();
          setPhase("limited");
          return;
        }
        if (res.status === 404) {
          baseline ??= 0;
          setPhase("waiting");
          return;
        }
        if (!res.ok) throw new Error();
        const { station: st } = (await res.json()) as { station: Station };
        if (disposed) return;
        const seen = Date.parse(st.last_seen);
        if (st.station !== id || !Number.isFinite(seen) || !Number.isFinite(st.last_age_s) || st.last_age_s < -MAX_SKEW_SECONDS) throw new Error();
        // A reused token may already be active when the operator opens the page.
        confirmed = baseline !== undefined && seen > baseline && stationStatus(st.last_age_s) === "live" &&
          st.last_age_s <= MAX_SKEW_SECONDS + Math.ceil((Date.now() - lastCheck) / 1000);
        lastCheck = sentAt;
        baseline = Math.max(baseline ?? 0, seen);
        setReceipt({ last_seen: st.last_seen, last_age_s: st.last_age_s, via: st.via });
        setPhase(confirmed ? "confirmed" : "waiting");
      } catch {
        if (!disposed) setPhase("error");
        delay = 60_000;
      } finally {
        clearTimeout(timeout);
        request = undefined;
        pending = false;
        if (!disposed) {
          setBusy(false);
          if (!confirmed && !document.hidden) timer = setTimeout(poll, Math.min(2_147_483_647, delay));
        }
      }
    }
    check.current = poll;
    const visibility = () => {
      if (!confirmed) void poll();
    };
    document.addEventListener("visibilitychange", visibility);
    void poll();
    return () => {
      disposed = true;
      request?.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", visibility);
    };
  }, [id]);

  const done = phase === "confirmed";
  const message = {
    checking: "Checking for reports…",
    waiting: !receipt ? "Waiting for a report from this station"
      : stationStatus(receipt.last_age_s) === "live" ? "Recently active. Watching for a new report" : "No recent reports. Watching for data",
    confirmed: "Open Waters received a new report",
    error: "We couldn’t check just now. We’ll retry in a minute.",
    limited: "Too many checks. We’ll retry automatically.",
  }[phase];
  const protocol = receipt?.via && { mqtt: "MQTT", http: "HTTP", ws: "WebSocket", udp: "UDP" }[receipt.via];

  async function copyDetails() {
    try {
      await navigator.clipboard.writeText([
        `Station: ${id}`,
        `Output being checked: ${output}`,
        `Status at ${new Date().toISOString()}: ${message}`,
        `Last heard: ${receipt?.last_seen ?? "unknown"}`,
        `Last connection: ${protocol ?? "unknown"}`,
      ].join("\n"));
      setCopyStatus("Copied");
    } catch {
      setCopyStatus("Copy the public station ID below instead.");
    }
  }

  return (
    <div className="mt-4 space-y-3 text-body">
      <Tile>
        <div role="status">
          <h2 className="flex items-center gap-2 font-semibold">
            {done && <span aria-hidden className="size-2 shrink-0 rounded-full bg-accent" />}
            {message}
          </h2>
          {receipt && (
            <p className="mt-1 text-subhead text-fg-secondary">
              Last heard {new Date(receipt.last_seen).toLocaleString()}{protocol && ` · Last connection: ${protocol}`}
            </p>
          )}
        </div>
        <p className="mt-2 text-subhead text-fg-secondary">
          {done ? "If multiple receivers share this token, any of them can send this report." : "Keep this page open while you save and apply the output. It checks automatically."}
        </p>
        {receipt && (
          <Link className="mt-2 block py-2 text-accent" to={`/stations/${id}`}>View station activity</Link>
        )}
        {!done && (
          <button className="mt-2 py-2 text-accent disabled:opacity-50" disabled={busy || phase === "limited"} onClick={() => check.current()}>
            Check again
          </button>
        )}
      </Tile>
      {!done && (
        <Tile>
          <h2 className="font-semibold">Check AIS-catcher</h2>
          <label className="mt-2 block text-subhead">
            Output
            <select className="ml-2 rounded-lg bg-surface-subtle p-2" value={output} onChange={(e) => { setOutput(e.target.value); setCopyStatus(""); }}>
              <option>MQTT</option>
              <option>HTTP</option>
            </select>
          </label>
          <ol className="mt-2 list-decimal space-y-2 pl-5 text-subhead">
            <li>Look for new local AIS messages. In quiet waters you may need to wait for traffic.</li>
            <li>Enable the Open Waters output. {output === "MQTT"
              ? "Copy the complete MQTT URL, including :443. Keep the message format from your downloaded setup if you have one. If unsure, choose NMEA under Advanced settings → Message Format for a plain feed without measurements."
              : "Check the /v1/receive endpoint and copy the credentials from the HTTP example."} Save and apply.</li>
            <li>Compare the destination and station ID with your <a className="text-accent" href={TOKEN}>token page</a>. Check the logs for connection or authentication errors.</li>
          </ol>
          <button className="mt-2 py-2 text-subhead text-accent" onClick={copyDetails}>Copy support details</button>
          <span role="status" className="ml-2 text-subhead">{copyStatus}</span>
        </Tile>
      )}
      <p className="text-subhead text-fg-secondary">Public station ID <code className="block break-all select-all">{id}</code></p>
      <p className="text-subhead text-fg-secondary">For help, share this ID and any redacted error message. Keep your token and MQTT URL private.</p>
    </div>
  );
}
