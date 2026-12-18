package main

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// A personal token is minted for a key the client generated: ed25519, or ML-DSA-44 (FIPS 204) for clients that
// want a post-quantum key. Every mint is signed by that key over mintSignature.

const (
	algEd25519 = "ed25519"
	algMLDSA44 = "mldsa44"

	// A signed mint may ask for a token that expires after ttl seconds. The floor leaves time to connect with the
	// token after minting it; the ceiling keeps an expiring token short-lived, since a client that wants a long
	// one can leave ttl out and get a token that never expires.
	minMintTTL = 5 * time.Minute
	maxMintTTL = 30 * 24 * time.Hour
)

// strictB64 decodes base64url without padding and refuses non-zero pad bits, so one key has one spelling and
// therefore one subject.
var strictB64 = base64.RawURLEncoding.Strict()

// mintKey is a mint request's public key, decoded and checked for its algorithm.
type mintKey struct {
	alg string
	ed  ed25519.PublicKey
	ml  *mldsa.PublicKey
}

func parseMintKey(alg, pubkey string) (mintKey, error) {
	if alg == "" {
		alg = algEd25519
	}
	pk, err := strictB64.DecodeString(pubkey)
	switch alg {
	case algEd25519:
		if err != nil || len(pk) != ed25519.PublicKeySize {
			return mintKey{}, mintErrorf(400, "pubkey must be a base64url ed25519 public key")
		}
		return mintKey{alg: alg, ed: ed25519.PublicKey(pk)}, nil
	case algMLDSA44:
		var pub *mldsa.PublicKey
		if err == nil {
			pub, err = mldsa.NewPublicKey(mldsa.MLDSA44(), pk)
		}
		if err != nil {
			return mintKey{}, mintErrorf(400, "pubkey must be a base64url ML-DSA-44 public key")
		}
		return mintKey{alg: alg, ml: pub}, nil
	}
	return mintKey{}, mintErrorf(400, "alg must be ed25519 or mldsa44")
}

// sub is the token subject and station name for the key. An ed25519 key is short enough to be its own name. An
// ML-DSA-44 key is 1,312 bytes, so it is named by the first 16 bytes of its SHA-256.
func (k mintKey) sub() string {
	if k.alg == algEd25519 {
		return algEd25519 + ":" + base64.RawURLEncoding.EncodeToString(k.ed)
	}
	h := sha256.Sum256(k.ml.Bytes())
	return algMLDSA44 + ":" + base64.RawURLEncoding.EncodeToString(h[:16])
}

// verify checks sig over msg. ML-DSA-44 signs with an empty context, as FIPS 204's ML-DSA.Sign does by default.
func (k mintKey) verify(msg []byte, sigB64 string) bool {
	sig, err := strictB64.DecodeString(sigB64)
	if err != nil {
		return false
	}
	if k.alg == algEd25519 {
		return ed25519.Verify(k.ed, msg, sig)
	}
	return mldsa.Verify(k.ml, msg, sig, &mldsa.Options{}) == nil
}

// mintSignature is what a mint signs: plain lines, so no JSON canonicalization is needed. The key line is the
// pubkey as sent, prefixed with "mldsa44:" for an ML-DSA-44 key. A ttl adds a seventh line; without one the
// message is six lines, with no newline at the end.
func mintSignature(req mintRequest) []byte {
	key := req.Pubkey
	if req.Alg == algMLDSA44 {
		key = algMLDSA44 + ":" + key
	}
	b := "0"
	if req.BindIP {
		b = "1"
	}
	lines := []string{"aiscast-key", key, strconv.FormatInt(req.TS, 10), b, deref(req.Name), deref(req.VesselName)}
	if req.TTL != nil {
		lines = append(lines, strconv.FormatInt(*req.TTL, 10))
	}
	return []byte(strings.Join(lines, "\n"))
}

// checkMintFields refuses a request whose fields cannot be signed unambiguously or are out of bounds, before
// any signature work. A line break in a name would let one request's lines read as another's.
func checkMintFields(req mintRequest) error {
	if req.Sig == "" || req.TS == 0 {
		return mintErrorf(400, "a token request must be signed with the key: ts and sig are required (update the client)")
	}
	if strings.ContainsAny(deref(req.Name)+deref(req.VesselName), "\r\n") {
		return mintErrorf(400, "a name may not contain a line break")
	}
	if req.TTL != nil && (*req.TTL < int64(minMintTTL/time.Second) || *req.TTL > int64(maxMintTTL/time.Second)) {
		return mintErrorf(400, "ttl must be between "+strconv.Itoa(int(minMintTTL/time.Second))+" and "+strconv.Itoa(int(maxMintTTL/time.Second))+" seconds")
	}
	return nil
}

func mintErrorf(status int, msg string) *mintError { return &mintError{status: status, msg: msg} }
