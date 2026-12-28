import { createPrivateKey, sign } from "node:crypto";
import type { Identity } from "./identity.js";

const ACCOUNT_PAGE = "https://openwaters.io/account";

// The lines a claim signs, as the account checks them. The first line keeps this signature from passing as a mint request.
export function claimMessage(pubkey: string, ts: number): Buffer {
  return Buffer.from(["openwaters-station-claim", pubkey, String(ts)].join("\n"));
}

// The account page, with proof that whoever opens it was sent by the boat. Browsers keep a fragment out of requests, and so out of logs.
export function claimURL(identity: Identity, now = Date.now()): string {
  const ts = Math.floor(now / 1000);
  const key = createPrivateKey({ key: identity.jwk, format: "jwk" });
  const sig = sign(null, claimMessage(identity.pubkey, ts), key).toString("base64url");
  return `${ACCOUNT_PAGE}#claim=${identity.pubkey}.${ts}.${sig}`;
}
