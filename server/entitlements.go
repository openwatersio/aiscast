package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	entitlementPollInterval = 30 * time.Second
	entitlementMaxStaleness = 5 * time.Minute
)

var errInactiveEntitlement = errors.New("AIS subscription is inactive")

type entitlement struct {
	Conns       int
	Area        float64
	MMSIs       int
	AccessUntil int64
}

type entitlementSnapshot struct {
	entries    map[string]entitlement
	validUntil time.Time
}

type entitlementCache struct {
	snapshot atomic.Pointer[entitlementSnapshot]
}

func accountSubject(sub string) bool {
	return strings.HasPrefix(sub, "acct:") && len(sub) > len("acct:")
}

func (v *verifier) isAccountToken(cl *Claims) bool {
	return v != nil && v.accountIssuer != "" && cl.Kid == v.accountIssuer
}

func (c *entitlementCache) lookup(sub string, now time.Time) (entitlement, bool) {
	if c != nil {
		if s := c.snapshot.Load(); s != nil && now.Before(s.validUntil) {
			if e, ok := s.entries[sub]; ok && now.Unix() < e.AccessUntil {
				return e, true
			}
		}
	}
	return entitlement{}, false
}

func (c *entitlementCache) refresh(client *http.Client, endpoint, token string) error {
	started := time.Now()
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("invalid entitlement feed request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("entitlement feed request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("entitlement feed rejected request")
	}
	body := &io.LimitedReader{R: resp.Body, N: 8 << 20}
	dec := json.NewDecoder(body)
	payload, err := readEntitlementObject(dec)
	if err != nil || len(payload) != 2 || string(payload["complete"]) != "true" {
		return errors.New("invalid entitlement feed response")
	}
	if err := dec.Decode(new(any)); err != io.EOF || body.N == 0 {
		return errors.New("invalid entitlement feed response")
	}
	subs, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(payload["subs"])))
	if err != nil {
		return errors.New("invalid entitlement feed subscriptions")
	}
	entries := make(map[string]entitlement, len(subs))
	invalid := 0
	for sub, raw := range subs {
		var e struct {
			Conns       *int     `json:"conns"`
			Area        *float64 `json:"area"`
			MMSIs       *int     `json:"mmsis"`
			AccessUntil int64    `json:"access_until"`
		}
		fields, err := readEntitlementObject(json.NewDecoder(bytes.NewReader(raw)))
		if err != nil || len(fields) != 4 || fields["conns"] == nil || fields["area"] == nil ||
			fields["mmsis"] == nil || fields["access_until"] == nil || json.Unmarshal(raw, &e) != nil || !validSub(sub) || !accountSubject(sub) ||
			e.Conns == nil || *e.Conns <= 0 || e.Area == nil || (*e.Area < 0 && *e.Area != -1) ||
			e.MMSIs == nil || *e.MMSIs < 0 || e.AccessUntil <= 0 {
			invalid++
			continue
		}
		entries[sub] = entitlement{*e.Conns, *e.Area, *e.MMSIs, e.AccessUntil}
	}
	if invalid > 0 {
		log.Printf("AIS entitlements: ignored %d invalid entries", invalid)
	}
	c.snapshot.Store(&entitlementSnapshot{entries: entries, validUntil: started.Add(entitlementMaxStaleness)})
	return nil
}

func readEntitlementObject(dec *json.Decoder) (map[string]json.RawMessage, error) {
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("expected an entitlement object")
	}
	values := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || values[name] != nil {
			return nil, errors.New("invalid or duplicate entitlement field")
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

func (v *verifier) pollEntitlements() {
	endpoint, token := os.Getenv("ENTITLEMENTS_URL"), os.Getenv("ENTITLEMENTS_TOKEN")
	if v.accountIssuer == "" && endpoint == "" && token == "" {
		return
	}
	u, err := url.Parse(endpoint)
	if v.accountIssuer == "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || token == "" {
		log.Print("AIS entitlements require ACCOUNT_ISSUER_PUBKEY, an HTTPS ENTITLEMENTS_URL and ENTITLEMENTS_TOKEN")
		return
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ticker := time.NewTicker(entitlementPollInterval)
	defer ticker.Stop()
	for {
		if err := v.entitlements.refresh(client, endpoint, token); err != nil {
			log.Printf("AIS entitlements: %v", err)
		}
		<-ticker.C
	}
}

func (v *verifier) entitlementStillValid(cl *Claims) bool {
	now := time.Now()
	e, ok := v.entitlements.lookup(cl.Sub, now)
	return !v.revoked[cl.Sub] && ok && e.Conns == cl.Conns && e.Area == cl.Area && e.MMSIs == cl.MMSIs
}

func (v *verifier) watchEntitlement(ctx context.Context, cancel context.CancelFunc, cl *Claims) {
	if !v.isAccountToken(cl) {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if !v.entitlementStillValid(cl) {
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
