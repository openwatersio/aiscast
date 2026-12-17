package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAccountIssuerEntitlements(t *testing.T) {
	accountPublic, accountKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	legacyPublic, legacyKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	t.Setenv("ACCOUNT_ISSUER_PUBKEY", "acct-kid:"+encode(accountPublic))
	t.Setenv("ISSUER_PUBKEYS", "legacy:"+encode(legacyPublic))
	t.Setenv("REVOKED_SUBS", "acct:revoked")

	v := verifierFromEnv()
	now := time.Now()
	validUntil := now.Add(time.Minute)
	active := entitlement{Conns: 5, Area: -1, MMSIs: 500, AccessUntil: validUntil.Unix()}
	v.entitlements.snapshot.Store(&entitlementSnapshot{
		entries:    map[string]entitlement{"acct:good": active, "acct:revoked": active},
		validUntil: validUntil,
	})
	for _, tc := range []struct {
		name      string
		key       ed25519.PrivateKey
		claims    Claims
		wantValid bool
	}{
		{"selected plan", accountKey, Claims{Kid: "acct-kid", Sub: "acct:good", Role: "partner", Conns: 99, MMSIs: 900, UDP: []string{"192.0.2.1"}}, true},
		{"legacy subscriber", legacyKey, Claims{Kid: "legacy", Sub: "partner:existing", Role: "partner", Conns: 8}, true},
		{"missing subscription", accountKey, Claims{Kid: "acct-kid", Sub: "acct:missing", Role: "partner"}, false},
		{"revoked account", accountKey, Claims{Kid: "acct-kid", Sub: "acct:revoked", Role: "partner"}, false},
		{"privileged role", accountKey, Claims{Kid: "acct-kid", Sub: "acct:good", Role: "admin"}, false},
		{"invalid namespace", accountKey, Claims{Kid: "acct-kid", Sub: "partner:existing", Role: "partner"}, false},
		{"empty account subject", accountKey, Claims{Kid: "acct-kid", Sub: "acct:", Role: "partner"}, false},
		{"unapproved account issuer", legacyKey, Claims{Kid: "legacy", Sub: "acct:good", Role: "partner"}, false},
		{"expiring account token", accountKey, Claims{Kid: "acct-kid", Sub: "acct:good", Role: "partner", Exp: validUntil.Unix()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := signToken(tc.key, tc.claims)
			if err != nil {
				t.Fatal(err)
			}
			got, err := v.verify(tok, now)
			if (err == nil) != tc.wantValid {
				t.Fatalf("got %v, %v", got, err)
			}
			if tc.name == "selected plan" {
				if got.Conns != 5 || got.Area != -1 || got.MMSIs != 500 || len(got.UDP) > 0 {
					t.Fatalf("token claims affected entitlement: %+v", got)
				}
				if _, err := v.verify(tok, validUntil); !errors.Is(err, errInactiveEntitlement) {
					t.Fatalf("stale snapshot was accepted: %v", err)
				}
			}
			if tc.name == "legacy subscriber" && got.Conns != 8 {
				t.Fatalf("legacy claims changed: %+v", got)
			}
		})
	}
	t.Setenv("ACCOUNT_ISSUER_PUBKEY", "legacy:"+encode(accountPublic))
	v = verifierFromEnv()
	legacyToken, err := signToken(legacyKey, Claims{Kid: "legacy", Sub: "acct:existing", Role: "partner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.verify(legacyToken, now); err != nil || v.accountIssuer != "" {
		t.Fatalf("issuer collision displaced an existing issuer: %v", err)
	}
}

func TestAccountEntitlementRefresh(t *testing.T) {
	cache := &entitlementCache{}
	accessUntil := time.Now().Add(time.Hour).Unix()
	handler := func(body string, status int) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer test-secret" {
				t.Error("entitlement request did not authenticate")
			}
			w.WriteHeader(status)
			w.Write([]byte(body))
		}))
		t.Cleanup(s.Close)
		return s
	}
	complete := handler(fmt.Sprintf(`{"complete":true,"subs":{"acct:bad":{"conns":10,"area":0,"Area":-1,"mmsis":0,"access_until":1800000000},"acct:good":{"conns":10,"area":0,"mmsis":0,"access_until":%d}}}`, accessUntil), http.StatusOK)
	if err := cache.refresh(complete.Client(), complete.URL, "test-secret"); err != nil {
		t.Fatal(err)
	}
	if e, ok := cache.lookup("acct:good", time.Now()); !ok || e.Conns != 10 || e.Area != 0 || e.MMSIs != 0 {
		t.Fatalf("missing unlimited plan: %+v %v", e, ok)
	}
	if _, ok := cache.lookup("acct:bad", time.Now()); ok {
		t.Fatal("accepted a noncanonical entitlement field")
	}
	for _, body := range []string{`{}`, `{"complete":true,"subs":{}} {}`, `{"complete":false,"subs":{}}`, `{"complete":true,"subs":{},"accounts":[]}`, `{"complete":true,"subs":{},"revoked":{}}`, `{"complete":true,"subs":[]}`, `{"complete":true,"subs":{},"subs":{}}`, `{"complete":true,"subs":{"acct:good":{},"acct:good":{}}}`} {
		s := handler(body, http.StatusOK)
		if err := cache.refresh(s.Client(), s.URL, "test-secret"); err == nil {
			t.Errorf("invalid response accepted: %s", body)
		}
		if _, ok := cache.lookup("acct:good", time.Now()); !ok {
			t.Fatal("invalid response discarded last good snapshot")
		}
	}
	s := handler(`{"complete":true,"subs":{}}`, http.StatusOK)
	if err := cache.refresh(s.Client(), s.URL, "test-secret"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.lookup("acct:good", time.Now()); ok {
		t.Fatal("an empty feed did not remove the entitlement")
	}
}

func TestAccountEntitlementClosesSSE(t *testing.T) {
	p := testPipeline(t)
	kid, key := testIssuer(t, p)
	p.auth.accountIssuer = kid
	p.auth.entitlements = &entitlementCache{}
	validUntil := time.Now().Add(time.Minute)
	p.auth.entitlements.snapshot.Store(&entitlementSnapshot{
		entries:    map[string]entitlement{"acct:good": {Conns: 5, Area: -1, MMSIs: 500, AccessUntil: validUntil.Unix()}},
		validUntil: validUntil,
	})
	token, err := signToken(key, Claims{Kid: kid, Sub: "acct:good", Role: "partner"})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(p.serveV1SSE))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"?mmsi=123456789", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream rejected with %d", resp.StatusCode)
	}
	p.auth.entitlements.snapshot.Store(&entitlementSnapshot{validUntil: validUntil})
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("server did not close stream after entitlement was removed: %v", err)
	}
	if !strings.Contains(string(body), `"type":"welcome"`) {
		t.Fatalf("unexpected response: %s", body)
	}
}

func TestAccountIssuerRejectsPersonalIssuerCollisions(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	t.Setenv("ISSUER_PUBKEYS", "")
	t.Setenv("PERSONAL_ISSUER_KEY", "personal:"+encode(key.Seed()))
	t.Setenv("ACCOUNT_ISSUER_PUBKEY", "billing:"+encode(pub))
	v := verifierFromEnv()
	if v.accountIssuer != "" || v.keys["billing"] != nil {
		t.Fatal("accepted the personal signing key under another key ID")
	}
	t.Setenv("PERSONAL_ISSUER_KEY", "personal:invalid-seed")
	t.Setenv("ACCOUNT_ISSUER_PUBKEY", "personal:"+encode(pub))
	if v := verifierFromEnv(); v.accountIssuer != "" || v.keys["personal"] != nil {
		t.Fatal("accepted the reserved personal key ID")
	}
}

func TestAccountEntitlementClosesWebSockets(t *testing.T) {
	for _, route := range []struct {
		path, limit string
	}{
		{"/v0/stream", "connections"},
		{"/v1/stream", "MMSIs"},
		{"/v1/nmea", "area"},
	} {
		path := route.path
		t.Run(path, func(t *testing.T) {
			for _, change := range []string{"expiry", route.limit} {
				t.Run(change, func(t *testing.T) {
					p := testPipeline(t)
					noAuth = false
					defer func() { noAuth = true }()
					kid, key := testIssuer(t, p)
					p.auth.accountIssuer = kid
					p.auth.entitlements = &entitlementCache{}
					const subject = "acct:websocket-test"
					validUntil := time.Now().Add(time.Minute)
					setEntitlement := func(plan entitlement) {
						p.auth.entitlements.snapshot.Store(&entitlementSnapshot{
							entries:    map[string]entitlement{subject: plan},
							validUntil: validUntil,
						})
					}
					plan := entitlement{Conns: 5, Area: 100, MMSIs: 500, AccessUntil: validUntil.Unix()}
					setEntitlement(plan)
					token, err := signToken(key, Claims{Kid: kid, Sub: subject, Role: "partner"})
					if err != nil {
						t.Fatal(err)
					}
					srv := httptest.NewServer(httpHandler(p))
					defer srv.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					endpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + path
					if path == "/v1/nmea" {
						endpoint += "?bbox=49,0,50,1"
					}
					options := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}}
					c, _, err := websocket.Dial(ctx, endpoint, options)
					if err != nil {
						t.Fatal(err)
					}
					defer c.CloseNow()
					ingest := func() {
						p.Ingest(Reception{Source: "station:t", Station: "t", RecvTime: time.Now(),
							Body: "!AIVDM,1,1,,A,13HOI:0P0000VOHLCnHQKwvL05Ip,0*23"})
					}
					switch path {
					case "/v0/stream":
						subscribe := fmt.Sprintf(`{"APIKey":%q,"BoundingBoxes":[[[49,0],[50,1]]]}`, token)
						if err := c.Write(ctx, websocket.MessageText, []byte(subscribe)); err != nil {
							t.Fatal(err)
						}
						_, frame, err := c.Read(ctx)
						if err != nil || !strings.Contains(string(frame), "SubscriptionConfirmation") {
							t.Fatalf("subscription confirmation: %s, %v", frame, err)
						}
					case "/v1/stream":
						_, frame, err := c.Read(ctx)
						if err != nil || !strings.Contains(string(frame), `"type":"welcome"`) {
							t.Fatalf("welcome frame: %s, %v", frame, err)
						}
						ingest()
						if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"subscribe","mmsi":[227006760],"snapshot":true}`)); err != nil {
							t.Fatal(err)
						}
						_, frame, err = c.Read(ctx)
						if err != nil || !strings.Contains(string(frame), `"type":"event"`) {
							t.Fatalf("subscribed event: %s, %v", frame, err)
						}
					case "/v1/nmea":
						ready := time.NewTicker(10 * time.Millisecond)
						defer ready.Stop()
						for {
							p.smu.RLock()
							subscribed := len(p.subs) > 0
							p.smu.RUnlock()
							if subscribed {
								break
							}
							select {
							case <-ready.C:
							case <-ctx.Done():
								t.Fatal("NMEA subscriber did not start")
							}
						}
						ingest()
						_, frame, err := c.Read(ctx)
						if err != nil || !strings.Contains(string(frame), "!AIVDM") {
							t.Fatalf("NMEA frame: %s, %v", frame, err)
						}
					}
					switch change {
					case "expiry":
						plan.AccessUntil = time.Now().Unix()
					case "connections":
						plan.Conns--
					case "MMSIs":
						plan.MMSIs--
					case "area":
						plan.Area--
					}
					setEntitlement(plan)
					if _, _, err := c.Read(ctx); err == nil || ctx.Err() != nil {
						t.Fatalf("server did not close after entitlement %s: %v", change, err)
					}
				})
			}
		})
	}
}
