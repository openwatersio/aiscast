package main

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"
)

// seedKey is the key from a fixed 32-byte seed, signing deterministically so a vector reproduces.
func seedKey(t testing.TB, alg string, seed []byte) testKey {
	t.Helper()
	if alg == algEd25519 {
		sk := ed25519.NewKeyFromSeed(seed)
		return testKey{pub: base64.RawURLEncoding.EncodeToString(sk.Public().(ed25519.PublicKey)), sign: func(m []byte) []byte { return ed25519.Sign(sk, m) }}
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{alg: algMLDSA44, pub: base64.RawURLEncoding.EncodeToString(sk.PublicKey().Bytes()), sign: func(m []byte) []byte {
		s, err := sk.SignDeterministic(m, &mldsa.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}}
}

func vectorSeed() []byte {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	return seed
}

func ttlp(n int64) *int64 { return &n }

func hexSHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// TestMintVectorMLDSA44 pins the ML-DSA-44 test vector in server/README.md: the key from seed bytes 0x00 to
// 0x1f, signing deterministically a mint at ts 1765000000 for a one-day token.
func TestMintVectorMLDSA44(t *testing.T) {
	k := seedKey(t, algMLDSA44, vectorSeed())
	pk, _ := base64.RawURLEncoding.DecodeString(k.pub)
	if got := hexSHA(pk); got != "9f107644c1084526af3bc8098680b05499a2325a644e388fb4f970e058d19d46" || len(pk) != 1312 {
		t.Errorf("public key sha256 = %s (%d bytes)", got, len(pk))
	}
	if got := k.sub(); got != "mldsa44:nxB2RMEIRSavO8gJhoCwVA" {
		t.Errorf("subject = %s", got)
	}
	req := k.signReq(mintRequest{TS: 1765000000, TTL: ttlp(86400)})
	msg := mintSignature(req)
	if want := "aiscast-key\nmldsa44:" + k.pub + "\n1765000000\n0\n\n\n86400"; string(msg) != want {
		t.Errorf("message = %q", msg)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(req.Sig)
	if got := hexSHA(sig); got != "2e62db66804923ef97646fed575baa7b417782426366f388fb0ee87a329bf302" || len(sig) != 2420 {
		t.Errorf("signature sha256 = %s (%d bytes)", got, len(sig))
	}
	mk, err := parseMintKey(req.Alg, req.Pubkey)
	if err != nil {
		t.Fatal(err)
	}
	n := newStationNames()
	if err := n.checkMint(stationSource(mk.sub()), mk, req, time.Unix(1765000000, 0)); err != nil {
		t.Errorf("vector does not verify: %v", err)
	}
}

func TestMintKeys(t *testing.T) {
	p := mintPipeline(t)
	now := time.Now().Unix()
	for _, k := range []testKey{newTestKey(), newMLDSAKey()} {
		code, out := mint(t, p, k.signed(now, false, strp("Station "+k.sub()[:7]), nil), "")
		if code != 200 || out["signed"] != true || out["name_error"] != nil {
			t.Fatalf("%s: %d %v", k.sub(), code, out)
		}
		cl, _ := out["claims"].(map[string]any)
		if cl["sub"] != k.sub() || cl["exp"] != float64(0) {
			t.Errorf("claims: %v", cl)
		}
		id := stationSource(k.sub())
		p.stations.event(&Event{Station: id, Source: id, Time: time.Now(), MMSI: 1})
		if r := rowOf(t, p.stationRows(time.Now()), id); r.Name != "Station "+k.sub()[:7] {
			t.Errorf("row: %+v", r)
		}
		if code, _ := mint(t, p, k.signed(now, false, nil, nil), ""); code != 403 {
			t.Errorf("%s replayed ts: %d", k.alg, code)
		}
	}

	ml, ed, other := newMLDSAKey(), newTestKey(), newMLDSAKey()
	if !strings.HasPrefix(ml.sub(), "mldsa44:") || len(ml.sub()) != len("mldsa44:")+22 {
		t.Errorf("mldsa44 subject: %s", ml.sub())
	}
	for name, c := range map[string]struct {
		body string
		code int
	}{
		"unknown alg":             {strings.Replace(ed.signed(now, false, nil, nil), `"pubkey"`, `"alg":"rsa","pubkey"`, 1), 400},
		"ed25519 key as mldsa44":  {strings.Replace(ed.signed(now, false, nil, nil), `"pubkey"`, `"alg":"mldsa44","pubkey"`, 1), 400},
		"mldsa44 key as ed25519":  {strings.Replace(ml.signed(now, false, nil, nil), `"alg":"mldsa44",`, "", 1), 400},
		"non-canonical ed25519":   {strings.Replace(ed.signed(now, false, nil, nil), ed.pub, flipPadBits(ed.pub), 1), 400},
		"non-canonical mldsa44":   {strings.Replace(ml.signed(now, false, nil, nil), ml.pub, flipPadBits(ml.pub), 1), 400},
		"line break in a name":    {ed.signed(now, false, strp("Quissett\nHarbor"), nil), 400},
		"mldsa44 signed by other": {strings.Replace(other.signed(now, false, nil, nil), other.pub, ml.pub, 1), 403},
	} {
		if code, out := mint(t, p, c.body, ""); code != c.code || out["token"] != nil {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
}

// flipPadBits spells the same bytes with the unused bits of the last character set, which a lenient decoder
// accepts.
func flipPadBits(s string) string {
	last := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", s[len(s)-1])
	return s[:len(s)-1] + string("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"[last|1])
}

func TestMintTTL(t *testing.T) {
	p := mintPipeline(t)
	now := time.Now().Unix()
	for _, k := range []testKey{newTestKey(), newMLDSAKey()} {
		code, out := mint(t, p, k.body(mintRequest{TS: now, TTL: ttlp(3600)}), "")
		if code != 200 {
			t.Fatalf("%s ttl: %d %v", k.sub(), code, out)
		}
		cl, _ := out["claims"].(map[string]any)
		iat, exp := int64(cl["iat"].(float64)), int64(cl["exp"].(float64))
		if exp != iat+3600 {
			t.Errorf("exp %d, iat %d", exp, iat)
		}
	}

	k := newTestKey()
	for _, ttl := range []int64{0, -1, 299, 2592001} { // 0 is present, not absent: it must not mint a token that never expires
		if code, out := mint(t, p, k.body(mintRequest{TS: now, TTL: ttlp(ttl)}), ""); code != 400 || out["token"] != nil {
			t.Errorf("ttl %d: %d %v", ttl, code, out)
		}
	}
	for i, ttl := range []int64{300, 2592000} {
		if code, out := mint(t, p, k.body(mintRequest{TS: now + int64(i), TTL: ttlp(ttl)}), ""); code != 200 {
			t.Errorf("ttl %d: %d %v", ttl, code, out)
		}
	}
	// a ttl the key did not sign: added to a request signed without one, or changed from the one signed
	unsigned := strings.Replace(k.body(mintRequest{TS: now + 10}), `"ts"`, `"ttl":3600,"ts"`, 1)
	changed := strings.Replace(k.body(mintRequest{TS: now + 11, TTL: ttlp(3600)}), `"ttl":3600`, `"ttl":86400`, 1)
	dropped := strings.Replace(k.body(mintRequest{TS: now + 12, TTL: ttlp(3600)}), `"ttl":3600,`, ``, 1)
	for name, body := range map[string]string{"added": unsigned, "changed": changed, "dropped": dropped} {
		if code, out := mint(t, p, body, ""); code != 403 || out["body"] != "signature does not verify\n" {
			t.Errorf("ttl %s after signing: %d %v", name, code, out)
		}
	}
}

// TestMintTTLExpires: a token minted with a ttl verifies until then and is refused after, while one minted without
// a ttl never expires.
func TestMintTTLExpires(t *testing.T) {
	p := mintPipeline(t)
	pub, seed := newIssuerKey()
	t.Setenv("PERSONAL_ISSUER_KEY", "p:"+seed)
	pb, _ := base64.RawURLEncoding.DecodeString(pub)
	v := &verifier{keys: map[string]ed25519.PublicKey{"p": ed25519.PublicKey(pb)}, revoked: map[string]bool{}}
	k := newMLDSAKey()
	now := time.Now()
	tok, c, _, err := p.mintPersonal("203.0.113.1", "", k.signReq(mintRequest{TS: now.Unix(), TTL: ttlp(600)}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.verify(tok, time.Unix(c.Exp, 0)); err != nil {
		t.Errorf("at exp: %v", err)
	}
	if _, err := v.verify(tok, time.Unix(c.Exp+1, 0)); err == nil || err.Error() != "token expired" {
		t.Errorf("after exp: %v", err)
	}
	tok, _, _, err = p.mintPersonal("203.0.113.1", "", k.signReq(mintRequest{TS: now.Unix() + 1}))
	if err != nil {
		t.Fatal(err)
	}
	if cl, err := v.verify(tok, now.Add(100*365*24*time.Hour)); err != nil || cl.Exp != 0 {
		t.Errorf("no ttl, a century on: %+v %v", cl, err)
	}
}

func TestMintRefusesUnsigned(t *testing.T) {
	p := mintPipeline(t)
	k := newTestKey()
	for _, body := range []string{
		`{"pubkey":"` + k.pub + `"}`,
		`{"pubkey":"` + k.pub + `","ts":` + strconv.FormatInt(time.Now().Unix(), 10) + `}`,
		`{"pubkey":"` + newMLDSAKey().pub + `","alg":"mldsa44"}`,
	} {
		if code, out := mint(t, p, body, ""); code != 400 || out["token"] != nil || !strings.Contains(out["body"].(string), "must be signed") {
			t.Errorf("%.60s: %d %v", body, code, out)
		}
	}
	if got := p.stats.keysRefusedUnsigned.Load(); got != 3 {
		t.Errorf("refused unsigned counted %d", got)
	}
}

// TestRegisterFrameAlgorithms: both algorithms mint over /v1/stream's register frame, with a ttl, and an
// unsigned frame is refused.
func TestRegisterFrameAlgorithms(t *testing.T) {
	for _, k := range []testKey{newTestKey(), newMLDSAKey()} {
		t.Run(k.sub()[:7], func(t *testing.T) {
			p, write, read := registerConn(t, keysPerMinute)
			write(`{"type":"register","pubkey":"` + k.pub + `","alg":"` + k.alg + `"}`)
			if m := read(); m["type"] != "error" || !strings.Contains(m["error"].(string), "must be signed") {
				t.Fatalf("unsigned register: %v", m)
			}
			write(registerFrame(k, mintRequest{TTL: ttlp(3600), VesselName: strp("CERULEAN")}))
			key := read()
			if key["type"] != "key" || key["signed"] != true || key["name_error"] != nil {
				t.Fatalf("key frame: %v", key)
			}
			cl, err := p.auth.verify(key["token"].(string), time.Now())
			if err != nil || cl.Sub != k.sub() || cl.Exp == 0 || cl.Exp-cl.Iat != 3600 {
				t.Errorf("token: %+v %v", cl, err)
			}
			if w := read(); w["type"] != "welcome" || w["role"] != "personal" || w["sub"] != k.sub() {
				t.Errorf("welcome: %v", w)
			}
			write(`{"type":"publish","nmea":[]}`)
			if m := read(); m["type"] != "ack" {
				t.Errorf("publish: %v", m)
			}
			id := stationSource(k.sub())
			p.stations.event(&Event{Station: id, Source: id, Time: time.Now(), MMSI: 1})
			if r := rowOf(t, p.stationRows(time.Now()), id); r.Name != "CERULEAN" {
				t.Errorf("row: %+v", r)
			}
		})
	}
}
