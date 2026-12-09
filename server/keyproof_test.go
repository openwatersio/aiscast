package main

import (
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var b64 = base64.RawURLEncoding

// testSeeds are two fixed seeds: bytes 0 to 31, which the documented test vector uses, and 255 down to 224.
func testSeeds() (a, b []byte) {
	a, b = make([]byte, 32), make([]byte, 32)
	for i := range a {
		a[i], b[i] = byte(i), byte(255-i)
	}
	return a, b
}

// signProof makes a key proof the way a client does. ML-DSA signs deterministically so the vector reproduces.
func signProof(t testing.TB, alg string, seed []byte, host string, ms int64) string {
	t.Helper()
	var pk []byte
	var sign func([]byte) []byte
	switch alg {
	case algEd25519:
		sk := ed25519.NewKeyFromSeed(seed)
		pk = sk.Public().(ed25519.PublicKey)
		sign = func(m []byte) []byte { return ed25519.Sign(sk, m) }
	case algMLDSA44:
		sk, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), seed)
		if err != nil {
			t.Fatal(err)
		}
		pk = sk.PublicKey().Bytes()
		sign = func(m []byte) []byte {
			s, err := sk.SignDeterministic(m, &mldsa.Options{})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	}
	key := alg + ":" + b64.EncodeToString(pk)
	return key + "." + strconv.FormatInt(ms, 10) + "." + b64.EncodeToString(sign(keyProofMessage(key, host, ms)))
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// freshProofs gives a test its own replay memory and limits, and a process start before the vector's time.
func freshProofs(t *testing.T) {
	oldProofs, oldLimit, oldUse, oldKeys, oldStart := keyProofs, keyProofLimit, keyUseLimit, keysLimit, keyProofStart
	keyProofs, keyProofLimit, keyUseLimit, keysLimit, keyProofStart = newUsedProofs(1_000_000), newLimiter(keyProofLimit.max), newLimiter(keyUseLimit.max), newLimiter(keysPerMinute), time.Time{}
	t.Cleanup(func() {
		keyProofs, keyProofLimit, keyUseLimit, keysLimit, keyProofStart = oldProofs, oldLimit, oldUse, oldKeys, oldStart
	})
}

// TestKeyProofVector pins the test vector in server/README.md.
func TestKeyProofVector(t *testing.T) {
	freshProofs(t)
	seed, _ := testSeeds()
	const host, ms = "ais.example.org", int64(1765000000000)
	at := time.UnixMilli(ms)

	ed := signProof(t, algEd25519, seed, host, ms)
	if want := "ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg.1765000000000.MP1ML4e5NiyAJkZjSs9Jbhfeu0GwrM4Xby6UBjQFvR5pEvR0SWMhA1R5TmkpAa0-TacR5h-lgLyYL1n_ro0vCQ"; ed != want {
		t.Errorf("ed25519 proof = %s", ed)
	}
	sub, err := verifyKeyProof(ed, host, at)
	if err != nil || sub != "ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg" {
		t.Errorf("ed25519: %s %v", sub, err)
	}

	sk, _ := mldsa.NewPrivateKey(mldsa.MLDSA44(), seed)
	if h := sha256.Sum256(sk.PublicKey().Bytes()); hex.EncodeToString(h[:]) != "9f107644c1084526af3bc8098680b05499a2325a644e388fb4f970e058d19d46" {
		t.Errorf("mldsa44 public key sha256 = %x", h)
	}
	ml := signProof(t, algMLDSA44, seed, host, ms)
	if got := sha(ml); got != "57007b78798d36d7e6bb2cfc21ed1b8c43267f4de2d5cd0a25939679c3d95f14" || len(ml) != 5000 {
		t.Errorf("mldsa44 proof sha256 = %s (%d bytes)", got, len(ml))
	}
	sub, err = verifyKeyProof(ml, host, at)
	if err != nil || sub != "mldsa44:nxB2RMEIRSavO8gJhoCwVA" {
		t.Errorf("mldsa44: %s %v", sub, err)
	}
}

func TestKeyProofChecks(t *testing.T) {
	seed, other := testSeeds()
	now := time.UnixMilli(1765000000000)
	for _, alg := range []string{algEd25519, algMLDSA44} {
		t.Run(alg, func(t *testing.T) {
			freshProofs(t)
			ms := now.UnixMilli()
			good := signProof(t, alg, seed, "ais.example.org", ms)
			if _, err := verifyKeyProof(good, "ais.example.org", now); err != nil {
				t.Fatalf("good proof: %v", err)
			}
			if _, err := verifyKeyProof(good, "ais.example.org", now); err != errKeyUsed {
				t.Errorf("replayed proof: %v", err)
			}
			// one key connecting twice at once: each connection has its own proof
			if _, err := verifyKeyProof(signProof(t, alg, seed, "ais.example.org", ms+1), "ais.example.org", now); err != nil {
				t.Errorf("second proof from the same key: %v", err)
			}
			if _, err := verifyKeyProof(signProof(t, alg, seed, "ais.example.org", ms+2), "other.example.org", now); err != errKeyVerify {
				t.Errorf("proof for another host: %v", err)
			}
			old := now.Add(-6 * time.Minute).UnixMilli()
			if _, err := verifyKeyProof(signProof(t, alg, seed, "ais.example.org", old), "ais.example.org", now); err != errKeyTime {
				t.Errorf("stale proof: %v", err)
			}
			// a signature by another key under this key's name
			forged := signProof(t, alg, other, "ais.example.org", ms+3)
			parts := strings.Split(signProof(t, alg, seed, "ais.example.org", ms+3), ".")
			parts[2] = strings.Split(forged, ".")[2]
			if _, err := verifyKeyProof(strings.Join(parts, "."), "ais.example.org", now); err != errKeyVerify {
				t.Errorf("forged signature: %v", err)
			}
		})
	}
	for _, bad := range []string{"", "a.b", "ed25519:x.1.y.z", "nokind.1.AA", "ed25519:!!.1.AA", "ed25519:AA.x.AA"} {
		if _, err := verifyKeyProof(bad, "ais.example.org", now); err != errKeyMalformed {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := verifyKeyProof("rsa:AA.1765000000000.AA", "ais.example.org", now); err != errKeyAlg {
		t.Errorf("unknown algorithm: %v", err)
	}
}

func TestKeyProofHosts(t *testing.T) {
	freshProofs(t)
	old := keyProofHosts
	keyProofHosts = parseHosts("ais.example.org, AIS.other.org")
	t.Cleanup(func() { keyProofHosts = old })
	seed, _ := testSeeds()
	now := time.UnixMilli(1765000000000)
	ms := now.UnixMilli()
	// a server that answers any Host: the proof was made for evil.example.org and arrives with that Host
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "evil.example.org", ms), "evil.example.org", now); err != errKeyHost {
		t.Errorf("proof for a host not in PUBLIC_HOSTS: %v", err)
	}
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "ais.other.org", ms+1), "AIS.Other.org", now); err != nil {
		t.Errorf("listed host, any case: %v", err)
	}
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "ais.example.org:8443", ms+2), "ais.example.org:8443", now); err != nil {
		t.Errorf("listed host with a port: %v", err)
	}
}

func TestKeyProofCap(t *testing.T) {
	freshProofs(t)
	keyProofs = newUsedProofs(2)
	seed, _ := testSeeds()
	now := time.UnixMilli(1765000000000)
	for i := range 2 {
		if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.UnixMilli()+int64(i)), "h", now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.UnixMilli()+2), "h", now); err != errKeyBusy {
		t.Errorf("full: %v", err)
	}
	// once the remembered proofs are too old to verify, they make room
	later := now.Add(7 * time.Minute)
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", later.UnixMilli()), "h", later); err != nil {
		t.Errorf("after expiry: %v", err)
	}
}

// TestKeyProofEarly: a proof made before this process started is refused, since the proofs the last process
// accepted are not remembered.
func TestKeyProofEarly(t *testing.T) {
	freshProofs(t)
	seed, _ := testSeeds()
	now := time.UnixMilli(1765000000000)
	keyProofStart = now
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.UnixMilli()-1), "h", now); err != errKeyEarly {
		t.Errorf("proof from before the restart: %v", err)
	}
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.UnixMilli()), "h", now); err != nil {
		t.Errorf("proof after the restart: %v", err)
	}
}

func TestKeyProofParse(t *testing.T) {
	seed, _ := testSeeds()
	good := signProof(t, algEd25519, seed, "h", 1765000000000)
	// the same key with its unused pad bits set: decodes to the same bytes under a lenient decoder
	parts := strings.SplitN(good, ".", 2)
	alt := parts[0][:len(parts[0])-1] + "h." + parts[1]
	if _, err := parseKeyProof(alt); err != errKeyMalformed {
		t.Errorf("non-canonical key encoding: %v", err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "KEY "+good)
	if p, ok := requestKeyProof(r); !ok || p != good {
		t.Errorf("scheme in another case: %q %v", p, ok)
	}
	if normalHost("AIS.Example.org:443") != "ais.example.org" || normalHost("h:8443") != "h:8443" {
		t.Error("normalHost")
	}
}

// TestKeyProofStream: a key proof opens /v1/stream as the key's personal tier, publishes as its station, and
// answers REST; a bad proof is refused, never served as anonymous.
func TestKeyProofStream(t *testing.T) {
	freshProofs(t)
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+func() string { _, s := newIssuerKey(); return s }())
	p := testPipeline(t)
	allowAnon = false
	t.Cleanup(func() { allowAnon = true })
	p.auth = &verifier{keys: map[string]ed25519.PublicKey{}, revoked: map[string]bool{}}
	srv := httptest.NewServer(httpHandler(p))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	seed, _ := testSeeds()

	for _, alg := range []string{algEd25519, algMLDSA44} {
		t.Run(alg, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h := http.Header{"Authorization": {"Key " + signProof(t, alg, seed, host, time.Now().UnixMilli())}}
			c, _, err := websocket.Dial(ctx, "ws://"+host+"/v1/stream", &websocket.DialOptions{HTTPHeader: h})
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var w v1Welcome
			if json.Unmarshal(b, &w) != nil || w.Type != "welcome" || w.Role != "personal" || !strings.HasPrefix(w.Sub, alg+":") || !w.Limits.Publish {
				t.Fatalf("welcome: %s", b)
			}

			req, _ := http.NewRequest("GET", srv.URL+"/v1/vessels?bbox=0,0,1,1", nil)
			req.Header.Set("User-Agent", "test/1 (t@example.org)")
			req.Header.Set("Authorization", "Key "+signProof(t, alg, seed, host, time.Now().UnixMilli()+1))
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 200 {
				t.Errorf("REST with a key proof: %d", res.StatusCode)
			}
			// the same proof again is refused
			res, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Errorf("replayed proof on REST: %d", res.StatusCode)
			}
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := http.Header{"Authorization": {"Key " + signProof(t, algEd25519, seed, "elsewhere.example.org", time.Now().UnixMilli())}}
	c, _, err := websocket.Dial(ctx, "ws://"+host+"/v1/stream", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_, b, _ := c.Read(ctx)
	if !strings.Contains(string(b), errKeyVerify.Error()) {
		t.Errorf("proof for another host: %s", b)
	}
}

func TestKeyProofRevoked(t *testing.T) {
	freshProofs(t)
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+func() string { _, s := newIssuerKey(); return s }())
	p := testPipeline(t)
	seed, _ := testSeeds()
	sub := "ed25519:A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg"
	p.auth = &verifier{keys: map[string]ed25519.PublicKey{}, revoked: map[string]bool{sub: true}}
	r := httptest.NewRequest("GET", "http://ais.example.org/v1/stream", nil)
	r.Header.Set("Authorization", "Key "+signProof(t, algEd25519, seed, "ais.example.org", time.Now().UnixMilli()))
	if _, err := p.socketClaims(r); err == nil || err.Error() != "token revoked" {
		t.Errorf("revoked key: %v", err)
	}
}

// TestKeyProofLocksKey: a key's first proof is a signed mint. Nobody can then mint an unsigned token for it,
// and each address gets only so many new keys a minute.
func TestKeyProofLocksKey(t *testing.T) {
	freshProofs(t)
	_, seedIssuer := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seedIssuer)
	p := testPipeline(t)
	seed, _ := testSeeds()
	proofReq := func(seed []byte, ms int64) *http.Request {
		r := httptest.NewRequest("GET", "http://h/v1/stats", nil)
		r.RemoteAddr = "9.9.9.9:1"
		r.Header.Set("Authorization", "Key "+signProof(t, algEd25519, seed, "h", ms))
		return r
	}
	now := time.Now().UnixMilli()
	if _, err := p.socketClaims(proofReq(seed, now)); err != nil {
		t.Fatal(err)
	}
	pub := b64.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	r := httptest.NewRequest("POST", "/v1/keys", strings.NewReader(`{"pubkey":"`+pub+`"}`))
	r.RemoteAddr = "8.8.8.8:1"
	w := httptest.NewRecorder()
	p.serveKeys(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("unsigned mint for a key that has proven itself: %d %s", w.Code, w.Body.String())
	}

	// the same key again costs no new-key allowance; new keys do
	for i := range keysPerMinute + 1 {
		if _, err := p.socketClaims(proofReq(seed, now+int64(i)+1)); err != nil {
			t.Fatalf("known key, proof %d: %v", i, err)
		}
	}
	var err error
	for i := range keysPerMinute {
		s := make([]byte, 32)
		s[0], s[1] = 7, byte(i)
		if _, err = p.socketClaims(proofReq(s, now)); err != nil {
			break
		}
	}
	if err != errKeyRate {
		t.Errorf("new keys past the mint limit: %v", err)
	}
}

func TestKeyProofDisabled(t *testing.T) {
	seed, _ := testSeeds()
	// unset, and set to keys that mint no personal token
	for _, v := range []string{"", "p:not-base64!", "p:AAAA", "p"} {
		freshProofs(t)
		t.Setenv("PERSONAL_ISSUER_KEY", v)
		p := testPipeline(t)
		r := httptest.NewRequest("GET", "http://h/v1/stats", nil)
		r.Header.Set("Authorization", "Key "+signProof(t, algEd25519, seed, "h", time.Now().UnixMilli()))
		if _, err := p.socketClaims(r); err != errKeyDisabled {
			t.Errorf("PERSONAL_ISSUER_KEY=%q: %v", v, err)
		}
	}
}

// TestKeyProofRestart: a clean stop saves the proofs accepted, so the next process refuses them again and has
// no reason to refuse earlier proofs; after a crash nothing was saved, and proofs from before the start are refused.
func TestKeyProofRestart(t *testing.T) {
	freshProofs(t)
	path := t.TempDir() + "/keyproofs.json"
	seed, _ := testSeeds()
	now := time.Now()
	proof := signProof(t, algEd25519, seed, "h", now.UnixMilli())
	if _, err := verifyKeyProof(proof, "h", now); err != nil {
		t.Fatal(err)
	}
	if err := saveKeyProofs(path); err != nil {
		t.Fatal(err)
	}
	// still serving while it shuts down, the process refuses proofs the file would not hold
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.UnixMilli()+1), "h", now); err != errKeyBusy {
		t.Errorf("proof after the save: %v", err)
	}
	keyProofs = newUsedProofs(1_000_000) // the next process
	later := now.Add(time.Second)
	if n, err := loadKeyProofs(path, later); err != nil || n != 1 {
		t.Fatalf("load: %d %v", n, err)
	}
	if _, err := verifyKeyProof(proof, "h", later); err != errKeyUsed {
		t.Errorf("proof replayed after a clean restart: %v", err)
	}
	// a client whose clock is behind still connects right after a deploy
	if _, err := verifyKeyProof(signProof(t, algEd25519, seed, "h", now.Add(-time.Minute).UnixMilli()), "h", later); err != nil {
		t.Errorf("slow clock after a clean restart: %v", err)
	}

	// the file is consumed, so a crash of that process leaves none, and the one after refuses older proofs
	keyProofs = newUsedProofs(1_000_000)
	if _, err := loadKeyProofs(path, later); err == nil {
		t.Fatal("file not removed on load")
	}
	if _, err := verifyKeyProof(proof, "h", later); err != errKeyEarly {
		t.Errorf("proof from before a crash restart: %v", err)
	}
}

// TestKeyProofLimits: limits hold across addresses in one IPv6 /64, and per key.
func TestKeyProofLimits(t *testing.T) {
	freshProofs(t)
	_, seedIssuer := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seedIssuer)
	p := testPipeline(t)
	now := time.Now().UnixMilli()
	req := func(addr string, seed []byte, ms int64) *http.Request {
		r := httptest.NewRequest("GET", "http://h/v1/stats", nil)
		r.RemoteAddr = addr
		r.Header.Set("Authorization", "Key "+signProof(t, algEd25519, seed, "h", ms))
		return r
	}
	var err error
	for i := range keysPerMinute + 1 {
		s := make([]byte, 32)
		s[0], s[1] = 9, byte(i)
		if _, err = p.socketClaims(req(fmt.Sprintf("[2001:db8::%x]:1", i+1), s, now)); err != nil {
			break
		}
	}
	if err != errKeyRate {
		t.Errorf("new keys from rotating addresses in one /64: %v", err)
	}

	keyProofLimit = newLimiter(10_000)
	seed, _ := testSeeds()
	for i := range keyUseLimit.max + 1 {
		if _, err = p.socketClaims(req(fmt.Sprintf("10.0.%d.%d:1", i/250, i%250+1), seed, now+int64(i))); err != nil {
			break
		}
	}
	if err != errKeyRate {
		t.Errorf("one key's proofs past its limit: %v", err)
	}
	if authStatus(errKeyRate) != http.StatusTooManyRequests || authStatus(errKeyBusy) != http.StatusServiceUnavailable || authStatus(errKeyVerify) != http.StatusUnauthorized {
		t.Error("authStatus")
	}
}

// TestKeyProofReplaySpendsNothing: replaying a captured proof does not use up its key's allowance.
func TestKeyProofReplaySpendsNothing(t *testing.T) {
	freshProofs(t)
	_, seedIssuer := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seedIssuer)
	p := testPipeline(t)
	keyProofLimit = newLimiter(10_000)
	seed, _ := testSeeds()
	now := time.Now().UnixMilli()
	captured := signProof(t, algEd25519, seed, "h", now)
	req := func(proof string, i int) *http.Request {
		r := httptest.NewRequest("GET", "http://h/v1/stats", nil)
		r.RemoteAddr = fmt.Sprintf("10.1.%d.%d:1", i/250, i%250+1)
		r.Header.Set("Authorization", "Key "+proof)
		return r
	}
	if _, err := p.socketClaims(req(captured, 0)); err != nil {
		t.Fatal(err)
	}
	for i := range keyUseLimit.max + 1 {
		if _, err := p.socketClaims(req(captured, i+1)); err != errKeyUsed {
			t.Fatalf("replay %d: %v", i, err)
		}
	}
	if _, err := p.socketClaims(req(signProof(t, algEd25519, seed, "h", now+1), 999)); err != nil {
		t.Errorf("the key's own next proof after replays: %v", err)
	}
}

// TestKeyProofReplayBurst: copies of one proof arriving together spend at most one of the key's allowance.
func TestKeyProofReplayBurst(t *testing.T) {
	freshProofs(t)
	keyUseLimit = newLimiter(2)
	seed, _ := testSeeds()
	now := time.Now()
	captured := signProof(t, algEd25519, seed, "h", now.UnixMilli())
	k, err := parseKeyProof(captured)
	if err != nil {
		t.Fatal(err)
	}
	sub := k.sub()
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keyProofs.useCharged(k.sig, k.ms, now, func() bool { return keyUseLimit.allow(sub) })
		}()
	}
	wg.Wait()
	if !keyUseLimit.allow(sub) {
		t.Error("a burst of one proof spent more than one of the key's allowance")
	}
}
