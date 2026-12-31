package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	entitlementPollInterval = 30 * time.Second
	entitlementMaxStaleness = 5 * time.Minute // the default; ENTITLEMENTS_MAX_STALENESS overrides it
	replacementSkew         = 5 * time.Minute // how far ahead of this server's clock a replacement may be
	entitlementMaxBody      = 32 << 20
	feederRecheck           = 30 * time.Second // how long an account's feeder status is reused before its stations are summed again
)

var errInactiveEntitlement = errors.New("AIS subscription is inactive")

type entitlement struct {
	Conns       int
	Area        float64
	MMSIs       int
	AccessUntil int64
	Trial       bool // the subscription's trial is still running; a feed that never says so gives no trials
}

// account is one owner in the entitlement feed: the keys it owns, the UDP stations linked to it, and its plan.
type account struct {
	id   string
	keys []string
	udp  []string
	plan *entitlement // nil without a valid plan
}

// entitlementSnapshot is one valid feed. Its subscriptions and accounts count only until validUntil; its
// revocations and replacements count until a later valid feed replaces them.
type entitlementSnapshot struct {
	entries    map[string]entitlement
	accounts   map[string]*account // by owner id
	owners     map[string]*account // by key subject
	revoked    map[string]bool
	replaced   map[string]int64 // by key subject: its personal tokens issued before this time are refused
	hasOwners  bool             // the feed listed accounts, if only an empty object
	fetched    time.Time
	validUntil time.Time

	mu      sync.Mutex
	feeding map[string]feedStatus // by owner id
}

type feedStatus struct {
	at time.Time
	ok bool
}

type entitlementCache struct {
	snapshot     atomic.Pointer[entitlementSnapshot]
	statePath    string        // where the last valid feed is saved; "" saves nothing
	maxStaleness time.Duration // how long a feed's subscriptions and accounts count after it was fetched; 0 is entitlementMaxStaleness
	polling      atomic.Bool   // a feed is configured, so /metrics reports on it
	failures     [len(feedFailureReasons)]atomic.Int64
	saveFailures atomic.Int64
}

// entitlementsMisconfigured is set when the feed's settings are present but invalid, so no feed is polled. It is
// global because an invalid ACCOUNT_ISSUER_PUBKEY leaves the verifier with no cache to hold it.
var entitlementsMisconfigured atomic.Bool

// feedFailureReasons label failed refreshes in /metrics. They are fixed, so no label carries anything from the
// feed or its response.
var feedFailureReasons = [...]string{"request", "status", "read", "too_large", "invalid"}

const (
	feedFailRequest = iota
	feedFailStatus
	feedFailRead
	feedFailTooLarge
	feedFailInvalid
)

// window is how long a feed's subscriptions and accounts count after it was fetched.
func (c *entitlementCache) window() time.Duration {
	if c.maxStaleness > 0 {
		return c.maxStaleness
	}
	return entitlementMaxStaleness
}

// parseMaxStaleness reads ENTITLEMENTS_MAX_STALENESS, a Go duration. It only raises the window: below the default,
// a feed could lapse between two healthy polls, closing paid streams with no fetch failing. Unset or invalid, it is
// the default, and an invalid value is logged.
func parseMaxStaleness(v string) time.Duration {
	if v == "" {
		return entitlementMaxStaleness
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < entitlementMaxStaleness {
		log.Printf("ENTITLEMENTS_MAX_STALENESS=%q: want a duration of at least %v, such as 24h; using %v", v, entitlementMaxStaleness, entitlementMaxStaleness)
		return entitlementMaxStaleness
	}
	return d
}

func accountSubject(sub string) bool {
	return strings.HasPrefix(sub, "acct:") && len(sub) > len("acct:")
}

func (v *verifier) isAccountToken(cl *Claims) bool {
	return v != nil && v.accountIssuer != "" && cl.Kid == v.accountIssuer
}

func (c *entitlementCache) fresh(now time.Time) *entitlementSnapshot {
	if c != nil {
		if s := c.snapshot.Load(); s != nil && now.Before(s.validUntil) {
			return s
		}
	}
	return nil
}

func (c *entitlementCache) lookup(sub string, now time.Time) (entitlement, bool) {
	if s := c.fresh(now); s != nil {
		if e, ok := s.entries[sub]; ok && now.Unix() < e.AccessUntil {
			return e, true
		}
	}
	return entitlement{}, false
}

// account is the account that owns sub, from a feed no older than the cache's window. A stale feed links no
// key to an account, so every personal token falls back to its own allowance.
func (c *entitlementCache) account(sub string, now time.Time) *account {
	if s := c.fresh(now); s != nil {
		return s.owners[sub]
	}
	return nil
}

// knowsAccounts is whether this server polls an entitlement feed, the one place it learns of accounts.
func (v *verifier) knowsAccounts() bool {
	return v != nil && v.entitlements != nil && v.entitlements.polling.Load()
}

// lastAccount is the account that owns sub in the last valid feed, however old, for a limit an account lifts: an
// outage of the accounts service must not take away what a signed-in caller had. Without one, sure is whether the
// feed can say so: it lists accounts, and is fresh enough to hold one made since the last poll or two.
func (c *entitlementCache) lastAccount(sub string, now time.Time) (a *account, sure bool) {
	s := c.snapshot.Load()
	if s == nil || !s.hasOwners {
		return nil, false
	}
	if a := s.owners[sub]; a != nil {
		return a, true
	}
	return nil, now.Sub(s.fetched) < entitlementMaxStaleness
}

// revokedSub is whether the last valid feed revoked sub, however old the feed is.
func (c *entitlementCache) revokedSub(sub string) bool {
	if c == nil {
		return false
	}
	s := c.snapshot.Load()
	return s != nil && s.revoked[sub]
}

// replacedAt is when sub's owner last replaced its token, in unix seconds, or 0, however old the feed is.
func (c *entitlementCache) replacedAt(sub string) int64 {
	if c == nil {
		return 0
	}
	s := c.snapshot.Load()
	if s == nil {
		return 0
	}
	return s.replaced[sub]
}

// feeds is whether an account's stations delivered feederMinEvents24h between them in the last 24 h,
// reused for feederRecheck so that a stream's watcher does not sum them every second.
func (c *entitlementCache) feeds(a *account, now time.Time, sum func(ids []string) int64) bool {
	s := c.snapshot.Load()
	if s == nil {
		return false
	}
	s.mu.Lock()
	st, ok := s.feeding[a.id]
	s.mu.Unlock()
	if ok && now.Sub(st.at) < feederRecheck && !now.Before(st.at) {
		return st.ok
	}
	seen := map[string]bool{}
	var ids []string
	for _, k := range a.keys {
		if s.owners[k] != a { // a key listed under two accounts belongs to neither, so its station counts for neither
			continue
		}
		if id := stationSource(k); !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, id := range a.udp {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	st = feedStatus{at: now, ok: sum(ids) >= feederMinEvents24h}
	s.mu.Lock()
	if s.feeding == nil {
		s.feeding = map[string]feedStatus{}
	}
	s.feeding[a.id] = st
	s.mu.Unlock()
	return st.ok
}

// refresh fetches the feed and, when it is valid, replaces the snapshot. A failure is counted by its reason.
func (c *entitlementCache) refresh(client *http.Client, endpoint, token string) error {
	reason, err := c.fetch(client, endpoint, token)
	if err != nil {
		c.failures[reason].Add(1)
	}
	return err
}

func (c *entitlementCache) fetch(client *http.Client, endpoint, token string) (int, error) {
	started := time.Now()
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return feedFailRequest, errors.New("invalid entitlement feed request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return feedFailRequest, errors.New("entitlement feed request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return feedFailStatus, errors.New("entitlement feed rejected request")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, entitlementMaxBody+1))
	if err != nil {
		return feedFailRead, errors.New("entitlement feed response unreadable")
	}
	if len(body) > entitlementMaxBody {
		return feedFailTooLarge, fmt.Errorf("entitlement feed larger than %d MiB", entitlementMaxBody>>20)
	}
	s, err := parseEntitlementFeed(body)
	if err != nil {
		return feedFailInvalid, err
	}
	s.fetched, s.validUntil = started, started.Add(c.window())
	c.snapshot.Store(s)
	if err := c.save(body, started); err != nil {
		c.saveFailures.Add(1)
		log.Printf("AIS entitlements: saving the feed: %v", err)
	}
	return 0, nil
}

// writeMetrics reports the feed's age and failed refreshes while a feed is configured, and whether its settings
// were refused. The age is absent until a feed is fetched or restored. Nothing from the feed's contents is written.
func (c *entitlementCache) writeMetrics(w io.Writer, now time.Time) {
	if entitlementsMisconfigured.Load() {
		metricHead(w, "aiscast_entitlements_misconfigured", "gauge", "1 when entitlement feed settings are present but invalid, so paid plans and accounts never apply")
		fmt.Fprintln(w, "aiscast_entitlements_misconfigured 1")
	}
	if c == nil || !c.polling.Load() {
		return
	}
	metricHead(w, "aiscast_entitlements_max_staleness_seconds", "gauge", "how long the entitlement feed's subscriptions and accounts count after it was fetched (ENTITLEMENTS_MAX_STALENESS)")
	fmt.Fprintf(w, "aiscast_entitlements_max_staleness_seconds %g\n", c.window().Seconds())
	if s := c.snapshot.Load(); s != nil {
		metricHead(w, "aiscast_entitlements_age_seconds", "gauge", "seconds since the entitlement feed in use was fetched; past the max staleness, paid plans and accounts no longer apply")
		fmt.Fprintf(w, "aiscast_entitlements_age_seconds %.0f\n", now.Sub(s.fetched).Seconds())
	}
	metricHead(w, "aiscast_entitlements_refresh_failures_total", "counter", "entitlement feed fetches that failed, by reason; the last valid feed stays in use")
	for i, r := range feedFailureReasons {
		fmt.Fprintf(w, "aiscast_entitlements_refresh_failures_total{reason=%q} %d\n", r, c.failures[i].Load())
	}
	metricHead(w, "aiscast_entitlements_save_failures_total", "counter", "valid feeds that could not be saved to ENTITLEMENTS_STATE, so a restart would not restore them")
	fmt.Fprintf(w, "aiscast_entitlements_save_failures_total %d\n", c.saveFailures.Load())
}

// entitlementState is the file the last valid feed is saved in, so a restart keeps its revocations and, while
// it is fresh, its subscriptions and accounts. It links stations to owners, so it is readable only by the
// server's user and its contents are never logged.
type entitlementState struct {
	Fetched int64           `json:"fetched"` // unix seconds the feed was requested at
	Feed    json.RawMessage `json:"feed"`
}

func (c *entitlementCache) save(feed []byte, fetched time.Time) error {
	if c.statePath == "" {
		return nil
	}
	data, err := json.Marshal(entitlementState{Fetched: fetched.Unix(), Feed: feed})
	if err != nil {
		return err
	}
	tmp := c.statePath + ".tmp"
	os.Remove(tmp) // made afresh, so it carries writeSynced's 0600 whatever an earlier one had
	if err := writeSynced(tmp, data); err != nil {
		return err
	}
	return os.Rename(tmp, c.statePath)
}

// load restores the feed save wrote, with the time it was fetched, so its freshness runs from then.
func (c *entitlementCache) load() error {
	data, err := os.ReadFile(c.statePath)
	if err != nil {
		return err
	}
	var st entitlementState
	if json.Unmarshal(data, &st) != nil || st.Fetched <= 0 {
		return errors.New("unreadable state file")
	}
	s, err := parseEntitlementFeed(st.Feed)
	if err != nil {
		return err
	}
	s.fetched = time.Unix(st.Fetched, 0)
	s.validUntil = s.fetched.Add(c.window())
	c.snapshot.Store(s)
	return nil
}

var (
	ownerIDShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`).MatchString
	udpIDShape   = regexp.MustCompile(`^udp:[0-9a-f]{12}$`).MatchString
)

// parseEntitlementFeed reads one feed. The feed as a whole is refused when it is not one complete JSON object
// with complete set to true and a subs object, when a field it knows has the wrong type, or when the feed, a
// subscription, an account, a plan, or replaced repeats a field; the last valid feed then stays in force. Fields it does not know are ignored, so the
// accounts service can add them before this server reads them. A subscription, account, revocation or replacement that is
// invalid on its own is skipped and counted in the log.
func parseEntitlementFeed(body []byte) (*entitlementSnapshot, error) {
	invalidFeed := errors.New("invalid entitlement feed response")
	dec := json.NewDecoder(bytes.NewReader(body))
	payload, err := readEntitlementObject(dec)
	if err != nil || string(payload["complete"]) != "true" || payload["subs"] == nil {
		return nil, invalidFeed
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, invalidFeed
	}
	subs, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(payload["subs"])))
	if err != nil {
		return nil, errors.New("invalid entitlement feed subscriptions")
	}
	s := &entitlementSnapshot{entries: make(map[string]entitlement, len(subs)), accounts: map[string]*account{},
		owners: map[string]*account{}, revoked: map[string]bool{}, replaced: map[string]int64{}}
	invalid := 0
	for sub, raw := range subs {
		e, ok, err := parseEntitlement(raw)
		if err != nil {
			return nil, err
		}
		if !ok || !validSub(sub) || !accountSubject(sub) {
			invalid++
			continue
		}
		s.entries[sub] = e
	}
	var badAccounts, badPlans, shared int
	if raw := payload["accounts"]; raw != nil {
		s.hasOwners = true
		accounts, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(raw)))
		if err != nil {
			return nil, errors.New("invalid entitlement feed accounts")
		}
		claimed := map[string]int{} // how many accounts list each key
		seen := map[string]bool{}   // owner ids, lower-cased: ones that differ only in case are one id given twice
		for id, raw := range accounts {
			a, planOK, ok, err := parseAccount(id, raw)
			if err != nil {
				return nil, err
			}
			// Checked before the entry's own validity, so an invalid copy of an id still voids a valid one.
			if lid := strings.ToLower(id); ownerIDShape(id) {
				if seen[lid] {
					badAccounts++
					delete(s.accounts, lid)
					continue
				}
				seen[lid] = true
			}
			if !ok {
				badAccounts++
				continue
			}
			if !planOK {
				badPlans++
			}
			s.accounts[a.id] = a
		}
		for _, a := range s.accounts {
			for _, k := range a.keys {
				claimed[k]++
			}
		}
		for _, a := range s.accounts {
			for _, k := range a.keys {
				if claimed[k] == 1 {
					s.owners[k] = a
				}
			}
		}
		for _, n := range claimed {
			if n > 1 {
				shared++
			}
		}
	}
	badRevoked := 0
	if raw := payload["revoked"]; raw != nil {
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) != nil || bytes.HasPrefix(bytes.TrimSpace(raw), []byte("null")) {
			return nil, errors.New("invalid entitlement feed revocations")
		}
		for _, r := range list {
			var sub string
			if json.Unmarshal(r, &sub) != nil || !validSub(sub) || !(keySub(sub) || accountSubject(sub)) { // only the subjects accounts hold
				badRevoked++
				continue
			}
			s.revoked[sub] = true
		}
	}
	badReplaced := 0
	if raw := payload["replaced"]; raw != nil {
		times, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(raw)))
		if err != nil {
			return nil, errors.New("invalid entitlement feed replacements")
		}
		// A time still to come, such as one in milliseconds, would refuse every token the key can mint.
		latest := time.Now().Add(replacementSkew).Unix()
		for sub, raw := range times {
			var at int64
			if json.Unmarshal(raw, &at) != nil || at <= 0 || at > latest || !validSub(sub) || !keySub(sub) { // null leaves at 0
				badReplaced++
				continue
			}
			s.replaced[sub] = at
		}
	}
	if invalid+badAccounts+badPlans+shared+badRevoked+badReplaced > 0 {
		log.Printf("AIS entitlements: ignored %d invalid entries, %d invalid accounts, %d invalid plans, %d keys listed under more than one account, %d invalid revocations, %d invalid replacements",
			invalid, badAccounts, badPlans, shared, badRevoked, badReplaced)
	}
	return s, nil
}

var entitlementFields = []string{"conns", "area", "mmsis", "access_until"}

// parseEntitlement reads a subscription or plan: its four limits must all be present and valid. Other fields
// are ignored, except one that differs from a limit's name only in case, which encoding/json would take as
// that limit, so the entry is refused instead of guessed at. A repeated field refuses the whole feed (err).
// trial is optional, and one that is not true or false counts as paid.
func parseEntitlement(raw json.RawMessage) (entitlement, bool, error) {
	fields, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(raw)))
	if errors.Is(err, errDuplicateField) {
		return entitlement{}, false, err
	}
	if err != nil {
		return entitlement{}, false, nil
	}
	for name := range fields {
		for _, f := range entitlementFields {
			if name != f && strings.EqualFold(name, f) {
				return entitlement{}, false, nil
			}
		}
	}
	var conns, mmsis int
	var area float64
	var until int64
	for name, dst := range map[string]any{"conns": &conns, "area": &area, "mmsis": &mmsis, "access_until": &until} {
		v := fields[name]
		if v == nil || bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, dst) != nil {
			return entitlement{}, false, nil
		}
	}
	if conns <= 0 || (area < 0 && area != -1) || mmsis < 0 || until <= 0 {
		return entitlement{}, false, nil
	}
	var trial bool
	json.Unmarshal(fields["trial"], &trial) // a mistake in it must not take limits from a paying subscription
	return entitlement{conns, area, mmsis, until, trial}, true, nil
}

// parseAccount reads one account entry. ok is false for an entry that is skipped whole: an owner id that is
// not a UUID, or keys or udp that are not lists of valid ids. planOK is false for a plan that is present but
// invalid, which gives the account no plan allowance. A repeated field refuses the whole feed (err).
func parseAccount(id string, raw json.RawMessage) (a *account, planOK, ok bool, err error) {
	fields, ferr := readEntitlementObject(json.NewDecoder(bytes.NewReader(raw)))
	if errors.Is(ferr, errDuplicateField) {
		return nil, false, false, ferr
	}
	if !ownerIDShape(id) || ferr != nil {
		return nil, false, false, nil
	}
	a = &account{id: strings.ToLower(id)}
	readIDs := func(name string, valid func(string) bool) ([]string, bool) {
		v := fields[name]
		if v == nil {
			return nil, true
		}
		var ids []string
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) || json.Unmarshal(v, &ids) != nil {
			return nil, false
		}
		seen := map[string]bool{}
		out := ids[:0]
		for _, s := range ids {
			if !valid(s) {
				return nil, false
			}
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return out, true
	}
	if a.keys, ok = readIDs("keys", func(s string) bool { return validSub(s) && !appSubject(s) }); !ok {
		return nil, false, false, nil
	}
	if a.udp, ok = readIDs("udp", udpIDShape); !ok {
		return nil, false, false, nil
	}
	planOK = true
	if raw := fields["plan"]; raw != nil && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		e, valid, err := parseEntitlement(raw)
		if err != nil {
			return nil, false, false, err
		}
		if valid {
			a.plan = &e
		} else {
			planOK = false
		}
	}
	return a, planOK, true, nil
}

var errDuplicateField = errors.New("invalid entitlement feed: a repeated field")

func readEntitlementObject(dec *json.Decoder) (map[string]json.RawMessage, error) {
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("expected an entitlement object")
	}
	values := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("invalid entitlement field")
		}
		if values[name] != nil {
			return nil, errDuplicateField
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		values[name] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return values, nil
}

// startEntitlements checks the feed's settings, restores the last saved feed, and starts polling. Without a feed
// configured it does nothing, and every token keeps its own allowance.
func (v *verifier) startEntitlements() {
	endpoint, token := os.Getenv("ENTITLEMENTS_URL"), os.Getenv("ENTITLEMENTS_TOKEN")
	if v.accountIssuer == "" && endpoint == "" && token == "" && os.Getenv("ACCOUNT_ISSUER_PUBKEY") == "" {
		return
	}
	u, err := url.Parse(endpoint)
	if v.accountIssuer == "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || token == "" {
		log.Print("AIS entitlements require ACCOUNT_ISSUER_PUBKEY, an HTTPS ENTITLEMENTS_URL and ENTITLEMENTS_TOKEN")
		entitlementsMisconfigured.Store(true)
		return
	}
	v.entitlements.maxStaleness = parseMaxStaleness(os.Getenv("ENTITLEMENTS_MAX_STALENESS"))
	v.entitlements.polling.Store(true)
	if path := env("ENTITLEMENTS_STATE", "entitlements.json"); path != "off" {
		v.entitlements.statePath = path
		if err := v.entitlements.load(); err == nil {
			log.Printf("AIS entitlements: restored the feed saved in %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Printf("AIS entitlements: %s: %v", path, err)
		}
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	go func() {
		ticker := time.NewTicker(entitlementPollInterval)
		defer ticker.Stop()
		for {
			if err := v.entitlements.refresh(client, endpoint, token); err != nil {
				log.Printf("AIS entitlements: %v", err)
			}
			<-ticker.C
		}
	}()
}

// isRevoked is whether sub is in REVOKED_SUBS or in the last valid feed's revocations.
func (v *verifier) isRevoked(sub string) bool {
	return v != nil && (v.revoked[sub] || !v.spared[sub] && v.entitlements.revokedSub(sub))
}

// isReplaced is whether cl is a personal token its key's owner has replaced: one issued before the time the last valid
// feed gives for the key. The key, its station and its newer tokens carry on. As with revocations, the feed cannot
// reach a node in NODE_SUBS.
func (v *verifier) isReplaced(cl *Claims) bool {
	return v != nil && cl.Role == "personal" && !v.spared[cl.Sub] && cl.Iat < v.entitlements.replacedAt(cl.Sub)
}

func (v *verifier) entitlementStillValid(cl *Claims) bool {
	e, ok := v.entitlements.lookup(cl.Sub, time.Now())
	return ok && e.Conns == cl.Conns && e.Area == cl.Area && e.MMSIs == cl.MMSIs
}

// accessLost is whether an open stream must close: its token was revoked or replaced, its subscription ended or changed,
// or the shared allowance it uses ended or changed.
func (p *Pipeline) accessLost(cl *Claims) bool {
	if p.auth.isRevoked(cl.Sub) || p.auth.isReplaced(cl) {
		return true
	}
	if own := cl.ownAllowance(); p.auth.isAccountToken(own) && !p.auth.entitlementStillValid(own) {
		return true
	}
	return cl.Allowance != "" && !p.stillShared(cl)
}

// watchAccess closes a stream, by cancelling its context, once accessLost says so of the claims current
// returns. Anonymous streams have nothing to lose and are not watched.
func (p *Pipeline) watchAccess(ctx context.Context, cancel context.CancelFunc, current func() *Claims) {
	if cl := current(); cl == nil || cl.Role == "anonymous" {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if cl := current(); cl != nil && cl.Role != "anonymous" && p.accessLost(cl) {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// fixedClaims is watchAccess's current for a stream whose claims never change.
func fixedClaims(cl *Claims) func() *Claims { return func() *Claims { return cl } }
