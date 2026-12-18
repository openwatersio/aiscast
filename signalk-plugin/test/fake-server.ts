import { createServer, type Server } from "node:http";
import { type AddressInfo } from "node:net";
import { WebSocketServer, type WebSocket } from "ws";

export interface FakeServer {
  url: string; // http://127.0.0.1:port
  frames: Record<string, unknown>[]; // every frame any client sent
  keyRequests: { pubkey: string; [k: string]: unknown }[];
  clients: WebSocket[]; // sockets the client side has confirmed open (it answered our ping)
  auth: string[]; // the Authorization header of every stream connection, in order
  agents: string[]; // the User-Agent of every token request and stream connection, in order
  token: string; // what POST /v1/keys hands out
  ack: boolean; // answer publish frames with ack (default true)
  keysStatus: number; // response code for POST /v1/keys
  keysSigned: boolean; // whether POST /v1/keys confirms a signed request, as a server that checks signatures does
  send(frame: unknown): void; // to every connected client
  waitForFrame(pred: (f: Record<string, unknown>) => boolean, timeoutMs?: number): Promise<Record<string, unknown>>;
  close(): Promise<void>;
}

// Enough of aiscast to drive the plugin: POST /v1/keys and a /v1/stream socket that records frames and acks.
export function startFakeServer(port = 0): Promise<FakeServer> {
  const frames: Record<string, unknown>[] = [];
  const keyRequests: { pubkey: string; [k: string]: unknown }[] = [];
  const clients: WebSocket[] = [];
  const auth: string[] = [];
  const agents: string[] = [];
  const waiters: { pred: (f: Record<string, unknown>) => boolean; resolve: (f: Record<string, unknown>) => void }[] = [];

  const http: Server = createServer((req, res) => {
    if (req.method === "POST" && req.url === "/v1/keys") {
      agents.push(req.headers["user-agent"] ?? "");
      let body = "";
      req.on("data", (c) => (body += c));
      req.on("end", () => {
        const keyReq = JSON.parse(body) as { pubkey: string; name?: string; vessel_name?: string; [k: string]: unknown };
        keyRequests.push(keyReq);
        // aiscast refuses a name with a line break: the signed lines could not tell it from the next field.
        if (/[\r\n]/.test((keyReq.name ?? "") + (keyReq.vessel_name ?? ""))) {
          res.statusCode = 400;
          res.end(JSON.stringify({ error: "a name may not contain a line break" }));
          return;
        }
        res.statusCode = fake.keysStatus;
        res.setHeader("content-type", "application/json");
        res.end(
          fake.keysStatus === 200
            ? JSON.stringify({
                token: fake.token,
                claims: { exp: Math.floor(Date.now() / 1000) + 30 * 86400 },
                ...(fake.keysSigned && keyRequests.at(-1)?.sig ? { signed: true } : {}),
              })
            : JSON.stringify({ error: "no personal issuer" }),
        );
      });
      return;
    }
    res.statusCode = 404;
    res.end();
  });
  const wss = new WebSocketServer({ server: http, path: "/v1/stream" });
  wss.on("connection", (ws, req) => {
    auth.push(req.headers.authorization ?? "");
    agents.push(req.headers["user-agent"] ?? "");
    // The client's readyState flips to OPEN after the server sees the connection; a pong proves it has.
    ws.ping();
    ws.once("pong", () => clients.push(ws));
    ws.on("message", (data) => {
      const f = JSON.parse(data.toString()) as Record<string, unknown>;
      frames.push(f);
      if (f.type === "publish" && fake.ack) ws.send(JSON.stringify({ type: "ack", n: (f.nmea as string[]).length }));
      for (const w of waiters.splice(0)) {
        if (w.pred(f)) w.resolve(f);
        else waiters.push(w);
      }
    });
    ws.on("close", () => {
      const i = clients.indexOf(ws);
      if (i >= 0) clients.splice(i, 1);
    });
  });

  const fake: FakeServer = {
    url: "",
    frames,
    keyRequests,
    clients,
    auth,
    agents,
    token: "ak1.test.token",
    ack: true,
    keysStatus: 200,
    keysSigned: true,
    send(frame) {
      for (const c of clients) c.send(JSON.stringify(frame));
    },
    waitForFrame(pred, timeoutMs = 5000) {
      const hit = frames.find(pred);
      if (hit) return Promise.resolve(hit);
      return new Promise((resolve, reject) => {
        const t = setTimeout(() => reject(new Error("timed out waiting for frame")), timeoutMs);
        waiters.push({
          pred,
          resolve: (f) => {
            clearTimeout(t);
            resolve(f);
          },
        });
      });
    },
    close() {
      for (const c of wss.clients) c.terminate();
      wss.close();
      return new Promise((resolve) => http.close(() => resolve()));
    },
  };

  return new Promise((resolve) => {
    http.listen(port, "127.0.0.1", () => {
      fake.url = `http://127.0.0.1:${(http.address() as AddressInfo).port}`;
      resolve(fake);
    });
  });
}
