package main

import "time"

// How far back a free caller may read a track. Copying the archive takes many identities, and tokens and
// addresses are free to make, so what an old range asks for is an account.

const (
	trackNoAccountSpan  = 7 * 24 * time.Hour
	trackNoAccountSlack = time.Hour // a client asking for exactly 7 days, or whose clock runs behind
	accountURL          = "https://openwaters.io/account"
)

// trackAccountRefusal is why cl may not read a track that starts at from, or "": on the free tiers a range past
// trackNoAccountSpan is for tokens in an account. A server without an entitlement feed knows no accounts, so nobody
// could meet the rule there and it does not apply.
func (p *Pipeline) trackAccountRefusal(cl *Claims, from, now time.Time) string {
	if !lowTier(cl) || !from.Before(now.Add(-trackNoAccountSpan-trackNoAccountSlack)) || p.auth == nil || p.auth.entitlements == nil {
		return ""
	}
	if cl != nil && cl.Role == "personal" {
		if a, sure := p.auth.entitlements.lastAccount(cl.Sub, now); a != nil || !sure {
			return ""
		}
	}
	return "track history older than 7 days needs a free Open Waters account: sign in at " + accountURL +
		", create an API token there, and send it with the request. Limits and plans: " + limitsURL
}
