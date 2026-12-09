package main

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A key proof lets a client authenticate with a key it generated, without a token: Authorization: Key
// <alg>:<pubkey>.<unix ms>.<sig>, the signature over keyProofMessage. A fresh proof per request or connection,
// bound to the server it was made for, so nothing a client sends can be replayed elsewhere or later the way a
// bearer token can. The key's claims are the personal tier, as a token minted for it would carry, and its first
// proof counts as a signed mint: it is charged to the address's mint limit and locks the key to signed requests.
const keyScheme = "key "

const (
	algEd25519 = "ed25519"
	algMLDSA44 = "mldsa44"
)

// keyProofHosts is PUBLIC_HOSTS: the names clients reach this server by. A proof names the host it was made
// for; with the list set, a proof for any other host is refused, whatever Host header the request carries.
// Unset, the request's Host header is trusted, as it is behind a proxy that routes only this server's names.
var keyProofHosts = parseHosts(os.Getenv("PUBLIC_HOSTS"))

func parseHosts(s string) map[string]bool {
	m := map[string]bool{}
	for _, h := range strings.Split(s, ",") {
		if h = normalHost(h); h != "" {
			m[h] = true
		}
	}
	return m
}

// normalHost is a host as a proof names it: lowercase, without a default port.
func normalHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	return strings.TrimSuffix(strings.TrimSuffix(h, ":443"), ":80")
}

// keyProofStart is the earliest proof time this process accepts. The proofs a process accepted are saved when it
// stops and restored by the next one (saveKeyProofs, loadKeyProofs), so after a deploy every proof still
// verifies once. After a crash nothing was saved, and a proof made before this process started might have been
// accepted by the last one, so loadKeyProofs sets this to the start time.
var keyProofStart time.Time

// keyProofLimit charges every proof to its network (the IPv4 address, or the IPv6 /64) before its signature is
// checked, and keyUseLimit charges each key once its proof verifies. A flood of proofs then costs verification
// and replay memory only at these rates, and rotating addresses within a /64, or proofs within one key, gains
// nothing. A key is charged only for proofs it signed, so nobody can spend another key's allowance.
var (
	keyProofLimit = newLimiter(2 * httpPerMinute)
	keyUseLimit   = newLimiter(2 * httpPerMinute)
)

// keyProofMessage is what a client signs: the key, the host it is connecting to, and the time.
func keyProofMessage(key, host string, ms int64) []byte {
	return []byte("aiscast-key\n" + key + "\n" + host + "\n" + strconv.FormatInt(ms, 10))
}

// keySub is the subject a key authenticates as. An ed25519 key is short enough to be its own name, as personal
// tokens have always named it. An ML-DSA-44 key is 1,312 bytes, so it is named by the first 16 bytes of its
// SHA-256.
func keySub(alg string, pk []byte) string {
	if alg == algEd25519 {
		return algEd25519 + ":" + base64.RawURLEncoding.EncodeToString(pk)
	}
	h := sha256.Sum256(pk)
	return alg + ":" + base64.RawURLEncoding.EncodeToString(h[:16])
}

var (
	errKeyMalformed = errors.New("malformed key proof")
	errKeyAlg       = errors.New("key proof algorithm must be ed25519 or mldsa44")
	errKeyVerify    = errors.New("key proof does not verify")
	errKeyHost      = errors.New("key proof is for another server")
	errKeyTime      = errors.New("key proof must be within 5 minutes of the server clock")
	errKeyEarly     = errors.New("key proof is older than this server process; make a new one")
	errKeyUsed      = errors.New("key proof already used")
	errKeyBusy      = errors.New("too many key proofs; try again later")
	errKeyReserved  = errors.New("this key is reserved for staff station names")
	errKeyDisabled  = errors.New("key proofs not enabled")
	errKeyRate      = errors.New("rate limited")
	errKeySave      = errors.New("could not save the station; try again")
)

// authStatus is the HTTP status for a refused credential: a key proof refused for load or timing is worth
// retrying, where a bad credential is not.
func authStatus(err error) int {
	switch err {
	case errKeyRate, errKeyEarly:
		return http.StatusTooManyRequests
	case errKeyBusy, errKeySave:
		return http.StatusServiceUnavailable
	}
	return http.StatusUnauthorized
}

// keyProof is a parsed proof, not yet verified.
type keyProof struct {
	key, alg string // key is "<alg>:<pubkey>" as sent, which is what was signed
	pk, sig  []byte
	ms       int64
}

func parseKeyProof(s string) (keyProof, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return keyProof{}, errKeyMalformed
	}
	alg, pkB64, ok := strings.Cut(parts[0], ":")
	if !ok {
		return keyProof{}, errKeyMalformed
	}
	enc := base64.RawURLEncoding.Strict() // one spelling per key, so a key has one subject
	pk, err1 := enc.DecodeString(pkB64)
	ms, err2 := strconv.ParseInt(parts[1], 10, 64)
	sig, err3 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return keyProof{}, errKeyMalformed
	}
	if alg != algEd25519 && alg != algMLDSA44 {
		return keyProof{}, errKeyAlg
	}
	return keyProof{key: parts[0], alg: alg, pk: pk, sig: sig, ms: ms}, nil
}

func (k keyProof) sub() string { return keySub(k.alg, k.pk) }

// verify checks the proof was made for host, recently, by the key it names, and has not been used before.
func (k keyProof) verify(host string, now time.Time) error {
	if err := k.check(host, now); err != nil {
		return err
	}
	return keyProofs.use(k.sig, k.ms, now)
}

// check is verify without recording the proof as used.
func (k keyProof) check(host string, now time.Time) error {
	host = normalHost(host)
	if len(keyProofHosts) > 0 && !keyProofHosts[host] && !keyProofHosts[hostOnly(host)] {
		return errKeyHost
	}
	at := time.UnixMilli(k.ms)
	if d := now.Sub(at); d > mintSkew || d < -mintSkew {
		return errKeyTime
	}
	if at.Before(keyProofStart) {
		return errKeyEarly
	}
	msg := keyProofMessage(k.key, host, k.ms)
	switch k.alg {
	case algEd25519:
		if len(k.pk) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(k.pk), msg, k.sig) {
			return errKeyVerify
		}
	case algMLDSA44:
		pub, err := mldsa.NewPublicKey(mldsa.MLDSA44(), k.pk)
		if err != nil || mldsa.Verify(pub, msg, k.sig, &mldsa.Options{}) != nil {
			return errKeyVerify
		}
	}
	return nil
}

// verifyKeyProof parses and verifies a proof sent to host, returning the subject it authenticates.
func verifyKeyProof(proof, host string, now time.Time) (string, error) {
	k, err := parseKeyProof(proof)
	if err != nil {
		return "", err
	}
	if err := k.verify(host, now); err != nil {
		return "", err
	}
	return k.sub(), nil
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

// keyProofs remembers each accepted proof until it is too old to verify anyway, so a captured proof opens
// nothing a second time. One key may connect several times at once, so proofs are told apart by their
// signature, not ordered by time. They are kept by the minute of their time, so expired ones drop out a minute
// at a time, and a cap bounds memory.
var keyProofs = newUsedProofs(1_000_000)

type usedProofs struct {
	sync.Mutex
	byMinute map[int64]map[[32]byte]bool
	n, max   int
	closed   bool // saved for the next process, so this one accepts no more
}

func newUsedProofs(max int) *usedProofs {
	return &usedProofs{byMinute: map[int64]map[[32]byte]bool{}, max: max}
}

func (u *usedProofs) use(sig []byte, ms int64, now time.Time) error {
	return u.useCharged(sig, ms, now, nil)
}

// useCharged records a proof as used. charge, when set, runs once the proof is known to be new and while it is
// being recorded; if it refuses, the proof is not recorded and the error is errKeyRate.
func (u *usedProofs) useCharged(sig []byte, ms int64, now time.Time, charge func() bool) error {
	k := sha256.Sum256(sig)
	minute := ms / 60_000
	u.Lock()
	defer u.Unlock()
	expired := now.Add(-mintSkew).UnixMilli()/60_000 - 1
	for m, set := range u.byMinute {
		if m < expired {
			u.n -= len(set)
			delete(u.byMinute, m)
		}
	}
	set := u.byMinute[minute]
	if set[k] {
		return errKeyUsed
	}
	if u.closed || u.n >= u.max {
		return errKeyBusy
	}
	if charge != nil && !charge() {
		return errKeyRate
	}
	if set == nil {
		set = map[[32]byte]bool{}
		u.byMinute[minute] = set
	}
	set[k] = true
	u.n++
	return nil
}

// requestKeyProof is the proof in a request's Authorization header, if it carries one.
func requestKeyProof(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < len(keyScheme) || !strings.EqualFold(h[:len(keyScheme)], keyScheme) {
		return "", false
	}
	return strings.TrimSpace(h[len(keyScheme):]), true
}

// warnKeyProofHosts says once at startup when key proofs trust the Host header.
func warnKeyProofHosts() {
	if personalEnabled() && len(keyProofHosts) == 0 {
		log.Printf("PUBLIC_HOSTS unset: key proofs are checked against the request's Host header, so only a proxy that routes this server's names alone keeps a proof made for another server from working here")
	}
}

// keyClaims verifies a request's key proof and returns the personal claims of its key. Key proofs are the
// personal tier without a token, so they work only where personal tokens do. A key's first proof is a signed
// mint: it is charged to the address's mint limit, and the key is locked to signed requests, saved before
// access is granted, so nobody can later mint an unsigned token for it.
func (p *Pipeline) keyClaims(r *http.Request, proof string) (*Claims, error) {
	if !personalEnabled() {
		return nil, errKeyDisabled
	}
	ip := clientIP(r)
	nk := netKey(ip)
	if !keyProofLimit.allow(nk) {
		p.stats.rateLimited.Add(1)
		return nil, errKeyRate
	}
	k, err := parseKeyProof(proof)
	if err != nil {
		return nil, err
	}
	sub := k.sub()
	if len(p.renameAuth.key) > 0 && sub == algEd25519+":"+base64.RawURLEncoding.EncodeToString(p.renameAuth.key) {
		return nil, errKeyReserved
	}
	id := stationSource(sub)
	known := p.names.signed(id)
	if !known && !keysLimit.allow(nk) {
		p.stats.rateLimited.Add(1)
		return nil, errKeyRate
	}
	now := time.Now()
	if err := k.check(r.Host, now); err != nil {
		return nil, err
	}
	// The key's limit is charged only once the proof is known to be new, in the same step that records it, so
	// replaying a captured proof spends nothing of the key's allowance however many copies arrive at once.
	if err := keyProofs.useCharged(k.sig, k.ms, now, func() bool { return keyUseLimit.allow(sub) }); err != nil {
		if err == errKeyRate {
			p.stats.rateLimited.Add(1)
		}
		return nil, err
	}
	if p.auth != nil && p.auth.revoked[sub] {
		return nil, errors.New("token revoked")
	}
	if p.names.lockSigned(id, now) {
		if err := p.names.write([]string{id}); err != nil {
			log.Printf("stations: %v", err)
			return nil, errKeySave
		}
	}
	c := personalClaims("", sub, now)
	return &c, nil
}

// keyProofsFile is the replay memory saved between processes.
type keyProofsFile struct {
	Minutes map[int64][]string `json:"minutes"` // minute of the proof time → base64 SHA-256 of each signature
}

// saveKeyProofs writes the proofs this process accepted, for the next process to restore. The process keeps
// serving while it shuts down, so from here on it refuses proofs (503), which the next process would not know of.
func saveKeyProofs(path string) error {
	keyProofs.Lock()
	keyProofs.closed = true
	f := keyProofsFile{Minutes: map[int64][]string{}}
	for m, set := range keyProofs.byMinute {
		for k := range set {
			f.Minutes[m] = append(f.Minutes[m], base64.StdEncoding.EncodeToString(k[:]))
		}
	}
	keyProofs.Unlock()
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// loadKeyProofs restores the proofs the last process saved when it stopped, and removes the file, so a later
// crash cannot leave this one's memory looking complete. Without the file the last process did not stop
// cleanly, so proofs made before now are refused.
func loadKeyProofs(path string, now time.Time) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		keyProofStart = now
		return 0, err
	}
	if err := os.Remove(path); err != nil {
		// a file left behind would make a later crash look like a clean stop
		keyProofStart = now
		log.Printf("key proofs: %v (refusing proofs made before this start)", err)
	}
	var f keyProofsFile
	if err := json.Unmarshal(b, &f); err != nil {
		keyProofStart = now
		return 0, err
	}
	n := 0
	keyProofs.Lock()
	defer keyProofs.Unlock()
	for m, sigs := range f.Minutes {
		for _, s := range sigs {
			raw, err := base64.StdEncoding.DecodeString(s)
			if err != nil || len(raw) != 32 {
				continue
			}
			set := keyProofs.byMinute[m]
			if set == nil {
				set = map[[32]byte]bool{}
				keyProofs.byMinute[m] = set
			}
			if !set[[32]byte(raw)] {
				set[[32]byte(raw)] = true
				keyProofs.n++
				n++
			}
		}
	}
	return n, nil
}
