import type { EventEmitter } from "node:events";
import { join } from "node:path";
import type { Plugin, ServerAPI } from "@signalk/server-api";
import { USER_AGENT } from "./agent.js";
import { Buddies, BUDDYLIST_OPTIONS } from "./buddies.js";
import { claimURL } from "./claim.js";
import { Downlink, type ReceiveMode } from "./downlink.js";
import {
  forgetToken,
  type Identity,
  loadIdentity,
  loadToken,
  normalizeVesselName,
  type Token,
  tokenSub,
} from "./identity.js";
import { Link } from "./link.js";
import { n2kToReport } from "./n2k.js";
import { isAis, isOwnShip } from "./nmea.js";
import { OwnShip, SOURCE_TAG } from "./ownship.js";
import { endpoints, UdpOut } from "./udp.js";
import { Uplink } from "./uplink.js";

export const PLUGIN_ID = "signalk-aiscast";
const DEFAULT_SERVER = "https://ais.openwaters.io";
const STATION_PAGE = "https://openwaters.io/ais/stations/"; // the web client for DEFAULT_SERVER
const AGREEMENT = "https://github.com/openwatersio/aiscast/blob/main/docs/contributor-agreement.md";
const CLAIM_PATH = "/claim";
const STATUS_EVERY = 5_000;
const TOKEN_CHECK_EVERY = 6 * 3600_000; // with a token: renew a few days before expiry
const TOKEN_RETRY_MIN = 60_000; // without one (network not up yet at boot, server down): retry soon, backing off
const TOKEN_RETRY_MAX = 30 * 60_000;

export interface Config {
  share?: {
    targets?: boolean;
    ownShip?: boolean;
    position?: boolean;
    udp?: { host?: string; port?: number }[];
  };
  receive?: { mode?: ReceiveMode; radiusNm?: number; nmea0183out?: boolean };
  advanced?: { server?: string; token?: string };
}

export default function (app: ServerAPI): Plugin {
  const events = app as unknown as EventEmitter;
  let generation = 0; // bumped by stop(); a start() still in its awaits checks it and gives up
  let teardown: (() => Promise<void>) | null = null;
  let stationHelp: string | null = null; // the boat's station page, once a token names the station
  let identity: Promise<Identity> | null = null;

  // Shared by start() and the claim route: two loads at once on a new install would each generate a key.
  const boatIdentity = (): Promise<Identity> =>
    (identity ??= loadIdentity(app.getDataDirPath()).catch((err) => {
      identity = null;
      throw err;
    }));

  // Read from the saved options, because the settings page is also shown while the plugin is disabled.
  const claimProblem = () => {
    const saved = app.readPluginOptions() as { configuration?: Config } | undefined;
    return claimRefusal(saved?.configuration ?? {});
  };

  const plugin: Plugin = {
    id: PLUGIN_ID,
    name: "aiscast",
    description:
      "Show nearby traffic without an AIS receiver and share what yours hears with Open Waters AIS, MarineTraffic, AISHub, and other AIS networks",
    schema: {
      type: "object",
      properties: {
        // No input: agreement and account only show the description in uiSchema. Signal K before 2.19 drops it without a title.
        agreement: { type: "null", title: "Contributor agreement" },
        share: {
          type: "object",
          title: "Share",
          properties: {
            targets: {
              type: "boolean",
              title: "Share AIS targets I receive",
              default: true,
            },
            ownShip: {
              type: "boolean",
              title: "Share my own ship's AIS transponder data",
              default: true,
            },
            position: {
              type: "boolean",
              title: "Fallback to self-reported AIS position",
              default: true,
            },
            udp: {
              type: "array",
              title: "Also send to other AIS networks",
              items: {
                type: "object",
                required: ["host", "port"],
                properties: {
                  host: { type: "string", title: "Host or IP address" },
                  port: { type: "integer", title: "UDP port", minimum: 1, maximum: 65535 },
                },
              },
            },
          },
        },
        receive: {
          type: "object",
          title: "Receive",
          properties: {
            mode: {
              type: "string",
              title: "Show traffic from aiscast",
              enum: ["off", "auto", "always"],
              enumNames: [
                "Off",
                "Auto (when no local receiver available)",
                "Always (fills in beyond local VHF range)",
              ],
              default: "auto",
            },
            radiusNm: {
              type: "number",
              title: "Radius around the vessel (nautical miles)",
              default: 50,
              minimum: 5,
              maximum: 200,
            },
            nmea0183out: {
              type: "boolean",
              title: "Send aiscast traffic to NMEA 0183 output",
              default: true,
            },
          },
        },
        advanced: {
          type: "object",
          title: "Advanced",
          properties: {
            server: {
              type: "string",
              title: "Server",
              default: DEFAULT_SERVER,
            },
            token: {
              type: "string",
              title: "Access token (optional)",
              description:
                "Leave empty: the plugin creates a keypair on first start and requests its own personal token, which works from any network address. Paste a token here only if the aiscast operator issued you one for a named station with higher limits.",
            },
          },
        },
        account: { type: "null", title: "Open Waters account" },
      },
    },
    // A function so the MMSI check runs fresh on every config-page load.
    uiSchema: () => ({
      "ui:order": ["agreement", "share", "receive", "advanced", "account"],
      // Signal K shows Markdown only in the description of a plain field, not in ui:help or on a section.
      agreement: {
        "ui:enableMarkdownInDescription": true,
        "ui:description": `By enabling this plugin, you agree to the [Open Waters AIS Contributor Agreement](${AGREEMENT}): the AIS data you share is dedicated to the public domain.`,
      },
      account: {
        "ui:enableMarkdownInDescription": true,
        "ui:description":
          claimProblem() ?? `[Claim this AIS station on Open Waters…](/plugins/${PLUGIN_ID}${CLAIM_PATH})`,
      },
      share: {
        // the checkbox widget puts schema descriptions above the label; ui:help renders below
        targets: {
          "ui:help":
            "Other vessels visible from a connected NMEA 0183/2000 AIS receiver.",
        },
        ownShip: {
          "ui:help":
            "Forward what the AIS transponder broadcasts; it is already public on VHF.",
        },
        position: app.getSelfPath("mmsi")
          ? {
              "ui:help":
                "When an AIS transponder is not available, but GPS position is, synthesize class B AIS reports from Signal K data.",
            }
          : {
              "ui:disabled": true,
              "ui:help": "Needs an MMSI in Vessel settings.",
            },
        // ui:help, as for the checkboxes: the form puts a description above the title
        udp: {
          "ui:help":
            "MarineTraffic, AISHub, and similar networks give you a host and a UDP port when you register a station with them. Each one added here gets what the switches above share, as plain NMEA 0183.",
        },
      },
      receive: {
        mode: { "ui:widget": "radio" },
        nmea0183out: {
          "ui:help":
            "Relay aiscast targets as !AIVDM on the nmea0183out event, so chartplotters and tablet apps reading the server's NMEA 0183 connections see them. NMEA cannot carry source credits: display the attribution from sensors.aiscast separately, or turn this off. Also turn off if another plugin (signalk-vessels-to-ais) already converts them.",
        },
      },
      advanced: {
        token: {
          "ui:widget": "password",
          ...(stationHelp && { "ui:help": stationHelp }),
        },
      },
    }),

    // Signed at the click, not put in uiSchema: other websites can read the settings of a server without security.
    registerWithRouter(router) {
      router.get(CLAIM_PATH, async (_req, res) => {
        res.set({ "Cache-Control": "no-store", "Referrer-Policy": "no-referrer" });
        try {
          const problem = claimProblem();
          if (problem) res.status(409).type("text").send(problem);
          else res.redirect(302, claimURL(await boatIdentity()));
        } catch (err) {
          app.error(`claim link: ${(err as Error).message}`);
          res.status(500).type("text").send("Could not read this boat's key. See the Signal K server log.");
        }
      });
    },

    start(config: object) {
      const gen = ++generation;
      startAsync(config as Config, gen).catch((err) => {
        app.setPluginError(`start failed: ${(err as Error).message}`);
      });
    },

    async stop() {
      generation++;
      const t = teardown;
      teardown = null;
      await t?.();
    },
  };

  async function startAsync(config: Config, gen: number): Promise<void> {
    const server = serverOf(config);
    const configuredToken = config.advanced?.token;
    const wsBase = server.replace(/^http/, "ws");
    const shareTargets = config.share?.targets ?? true;
    const shareOwn = config.share?.ownShip ?? true;
    // Absent from a config saved before the setting existed: off, so an upgrade never enables it silently.
    const sharePosition = config.share?.position ?? false;
    if (sharePosition && !app.getSelfPath("mmsi")) app.debug("self-reported position is on but no MMSI is set; nothing will be synthesized");
    const mode = config.receive?.mode ?? "auto";
    // On for configs saved before the setting existed, unlike the Share settings: this only decides where
    // traffic the user already asked for is shown, and a plotter seeing nothing is the surprising default.
    const relay0183 = config.receive?.nmea0183out ?? true;
    const radiusNm = Math.min(200, Math.max(5, config.receive?.radiusNm ?? 50));
    const dir = app.getDataDirPath();
    const log = (msg: string) => app.debug(msg);
    const live = () => gen === generation;

    const identity = await boatIdentity();
    if (!live()) return;
    let token: Token | null = null;
    let publishRefused = false;
    let errorShown = false; // the server keeps a plugin's last error on the Dashboard until the status entry is reset
    const reportError = (msg: string) => {
      errorShown = true;
      app.setPluginError(msg);
    };
    const clearError = () => {
      if (!errorShown) return;
      errorShown = false;
      app.setPluginStatus(""); // an empty status deletes the entry, lastError included
    };
    // The station aiscast files our publishes under, for the station page link: the active token's sub, so
    // an operator-issued token is recognized as well as a minted personal one.
    let selfSub: string | null = null;
    const refreshToken = async (): Promise<void> => {
      if (configuredToken) {
        token = {
          token: configuredToken,
          exp: Infinity,
          pubkey: identity.pubkey,
          server,
        };
      } else {
        try {
          // The station takes the boat's name only while own-ship sharing is on: that switch is how a boat
          // keeps its whereabouts private, and its name beside the station's coverage label would give them away.
          const name = app.getSelfPath("name");
          const vesselName = shareOwn && typeof name === "string" ? normalizeVesselName(name) : "";
          const t: Token & { nameError?: string } = await loadToken(dir, server, identity, vesselName);
          if (t.nameError) log(`aiscast did not take the vessel name "${vesselName}": ${t.nameError}`);
          token = t;
          clearError();
        } catch (err) {
          token = null;
          reportError(
            `No token: ${describe(err)}. Receiving only; nothing is shared with aiscast. Retrying.`,
          );
        }
      }
      selfSub = token ? (tokenSub(token.token) ?? `ed25519:${identity.pubkey}`) : null;
      stationHelp = stationPageHelp(server, selfSub);
    };
    await refreshToken();
    if (!live()) return;

    // Token in a header, not the URL, so it stays out of proxy and server logs.
    const l = new Link(
      () => `${wsBase}/v1/stream`,
      (): Record<string, string> => ({
        "User-Agent": USER_AGENT,
        ...(token ? { Authorization: `Bearer ${token.token}` } : {}),
      }),
      log,
    );
    const up = new Uplink(l, dir, log);
    // Independent of the aiscast link and token: the other networks get the sentences straight from here.
    const udp = new UdpOut(endpoints(config.share?.udp, (msg) => app.error(msg)), log);
    const own = new OwnShip(app, (s, now) => {
      up.hear(s, now, SOURCE_TAG);
      for (const sent of udp.send(s, true)) up.remember(sent, now);
    });
    const down = new Downlink(
      app,
      l,
      {
        mode,
        radiusNm,
        source: `${PLUGIN_ID}.net`,
        onReceived: (s) => up.remember(s),
        // The plugin listens on `nmea0183`, never on `nmea0183out`, so this cannot feed back into the uplink.
        onInjected: relay0183
          ? (s) => {
              // A sentence relayed long after it arrived (a cached static, repeated for plotters) can come
              // back in from an echoing multiplexer; it is aiscast's then as much as when it first arrived.
              up.remember(s);
              events.emit("nmea0183out", s);
            }
          : undefined,
      },
      log,
    );
    // The data dir is <config>/plugin-config-data/<id>; the buddylist plugin's options file is a sibling.
    const selfMmsi = app.getSelfPath("mmsi");
    const buddies = new Buddies(
      join(dir, "..", BUDDYLIST_OPTIONS),
      selfMmsi == null ? null : String(selfMmsi),
      (mmsis) => down.setBuddies(mmsis),
    );
    const canShare = () =>
      token !== null && !publishRefused && (shareTargets || shareOwn || sharePosition);
    up.enabled = canShare();

    l.on("open", () => {
      if (publishRefused) clearError();
      publishRefused = false;
      up.enabled = canShare();
    });
    l.on("error", (message) => {
      if (/token/i.test(message) && !/publish/.test(message)) {
        if (configuredToken) {
          reportError(
            `aiscast refused the configured token: ${message}. Clear Advanced → Access token and the plugin uses its own, which works from any network address.`,
          );
        } else {
          reportError(`aiscast refused the token: ${message}`);
          const refused = token?.token;
          // A fresh token reconnects at once; the same token again waits out the refusal backoff.
          forgetToken(dir)
            .then(refreshToken)
            .then(() => {
              up.enabled = canShare();
              if (token && token.token !== refused) l.reconnect();
            })
            .catch((err) => log(`token refresh: ${(err as Error).message}`));
        }
      } else if (/publish/.test(message)) {
        publishRefused = true;
        up.enabled = false;
        reportError(`aiscast refused publishing: ${message}`);
      } else if (/bbox/.test(message)) {
        reportError(
          `aiscast refused the subscription: ${message} (reduce the radius)`,
        );
      } else if (/mmsi/i.test(message)) {
        reportError(
          `aiscast refused the buddy list: ${message} (trim the buddy list)`,
        );
      } else {
        log(`aiscast: ${message}`);
      }
    });

    await up.start();
    if (!live()) {
      await up.stop();
      return;
    }
    udp.start();
    down.start();
    buddies.start();
    l.start();
    if (sharePosition) own.start();

    const onSentence = (sentence: unknown, source?: string, notBroadcast = false) => {
      if (typeof sentence !== "string" || !isAis(sentence)) return;
      const now = Date.now();
      const isOwn = isOwnShip(sentence);
      if (isOwn) own.heard(now);
      else down.localHeard(now);
      if (!(isOwn ? shareOwn : shareTargets)) return;
      up.hear(sentence, now, source);
      // A payload aiscast sent is not this boat's reception, and the other networks take receptions only.
      if (up.isEcho(sentence, now)) return;
      // An own report the transponder did not transmit is, to them, a self-reported position. What goes out
      // is remembered as it went out, split or rewritten: a destination that feeds back into this server
      // would otherwise send it round forever.
      for (const sent of udp.send(sentence, notBroadcast)) up.remember(sent, now);
    };
    const onNmea = (sentence: unknown) => onSentence(sentence);
    const onN2k = (msg: unknown) => {
      const m = msg as
        | { pgn?: number; fields?: Record<string, unknown> }
        | undefined;
      if (!m || typeof m.pgn !== "number") return;
      try {
        const report = n2kToReport(app, m as { pgn: number; fields?: Record<string, unknown> });
        if (report) onSentence(report.sentence, "n2k", report.notBroadcast);
      } catch (err) {
        log(`N2K PGN ${m.pgn}: ${(err as Error).message}`);
      }
    };
    events.on("nmea0183", onNmea);
    events.on("N2KAnalyzerOut", onN2k);

    // Token check: every 6 h once we have one; 1 → 30 min backoff while we don't.
    let tokenTimer: NodeJS.Timeout | null = null;
    let tokenRetry = TOKEN_RETRY_MIN;
    const scheduleTokenCheck = (delay: number) => {
      tokenTimer = setTimeout(() => {
        const before = token?.token;
        refreshToken()
          .catch((err) => log(`token refresh: ${describe(err)}`))
          .then(() => {
            if (!live()) return; // stop() landed mid-refresh; do not resurrect the timer
            up.enabled = canShare();
            if (token?.token !== before) l.reconnect();
            if (token) {
              tokenRetry = TOKEN_RETRY_MIN;
              scheduleTokenCheck(TOKEN_CHECK_EVERY);
            } else {
              tokenRetry = Math.min(TOKEN_RETRY_MAX, tokenRetry * 2);
              scheduleTokenCheck(tokenRetry);
            }
          });
      }, delay);
    };
    scheduleTokenCheck(token ? TOKEN_CHECK_EVERY : TOKEN_RETRY_MIN);

    let lastSent = 0;
    let lastAt = Date.now();
    const timers = [
      setInterval(() => {
        const now = Date.now();
        const perMin = Math.round(
          ((up.stats.sent - lastSent) * 60_000) / (now - lastAt),
        );
        lastSent = up.stats.sent;
        lastAt = now;
        const key = identity.pubkey.slice(0, 8);
        const upText = up.enabled
          ? `↑ ${perMin}/min (queue ${up.stats.queued})`
          : "↑ off";
        const downText = down.stats.subscribed
          ? `↓ ${down.stats.targets} targets`
          : mode === "off"
            ? "↓ off"
            : "↓ idle";
        const buddyText =
          buddies.mmsis.length > 0
            ? `  buddies ${down.buddiesSeen()}/${buddies.mmsis.length}`
            : "";
        const linkText = l.open
          ? "connected"
          : l.lastRefusal
            ? `refused: ${l.lastRefusal}`
            : "reconnecting";
        const udpText = udp.count > 0 ? `  UDP ×${udp.count}` : "";
        app.setPluginStatus(`key ${key}…  ${upText}${udpText}  ${downText}${buddyText}  ${linkText}`);
      }, STATUS_EVERY),
    ];

    teardown = async () => {
      for (const t of timers) clearInterval(t);
      if (tokenTimer) clearTimeout(tokenTimer);
      events.removeListener("nmea0183", onNmea);
      events.removeListener("N2KAnalyzerOut", onN2k);
      own.stop();
      udp.stop();
      buddies.stop();
      down.stop();
      await up.stop();
      l.stop();
    };
    if (!live()) {
      const t = teardown;
      teardown = null;
      await t();
    }
  }

  return plugin;
}

function serverOf(config: Config): string {
  return (config.advanced?.server || DEFAULT_SERVER).replace(/\/+$/, "");
}

// Why the boat's station cannot join an Open Waters account with the plugin's own key, or null when it can.
export function claimRefusal(config: Config): string | null {
  if (serverOf(config) !== DEFAULT_SERVER) return "Accounts are only for stations that share with Open Waters AIS.";
  if (config.advanced?.token) {
    return "This station uses the token in Advanced → Access token, so it cannot be added to an account from here.";
  }
  return null;
}

// The station page exists only on the web client for DEFAULT_SERVER, so another server gets no help text.
export function stationPageHelp(server: string, sub: string | null): string | null {
  return server === DEFAULT_SERVER && sub ? `This boat's station page: ${STATION_PAGE}station:${sub}` : null;
}

// fetch's "fetch failed" hides the real reason (ECONNREFUSED, ENOTFOUND, a TLS error) in `cause`.
function describe(err: unknown): string {
  const e = err as {
    message?: string;
    cause?: { code?: string; message?: string };
  };
  const cause = e.cause?.code ?? e.cause?.message;
  return cause ? `${e.message} (${cause})` : (e.message ?? String(err));
}
