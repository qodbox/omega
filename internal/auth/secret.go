package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
)

// Digest is a keyed hash of a value for one purpose (the OAuth trip cookie,
// for one). A value signed this way cannot be forged without the signing
// secret, and a digest made for one purpose never verifies for another.
func (g *Guard) Digest(purpose, value string) string {
	return digest(g.secret, purpose, value)
}

func digest(secret []byte, purpose, value string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

// MatchDigest reports whether given is the digest of value for purpose under
// the current secret or, during a rotation, the previous one. The comparison
// takes constant time.
func (g *Guard) MatchDigest(purpose, value, given string) bool {
	if subtle.ConstantTimeCompare([]byte(g.Digest(purpose, value)), []byte(given)) == 1 {
		return true
	}
	if len(g.previous) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(digest(g.previous, purpose, value)), []byte(given)) == 1
}

// Rotating reports whether a previous secret is still accepted.
func (g *Guard) Rotating() bool { return len(g.previous) > 0 }

// verify reads a token signed with the current secret or, during a rotation,
// with the previous one. A token is only ever signed with the current secret,
// so once AUTH_SECRET_PREVIOUS is removed every old token stops working.
func (g *Guard) verify(raw, kind string) (Claims, error) {
	claims, err := VerifyIssued(g.secret, raw, kind, g.cfg.Issuer)
	if errors.Is(err, ErrSignature) && len(g.previous) > 0 {
		return VerifyIssued(g.previous, raw, kind, g.cfg.Issuer)
	}
	return claims, err
}

// RefreshClaims reads a refresh token without spending it.
func (g *Guard) RefreshClaims(raw string) (Claims, error) {
	return g.verify(raw, KindRefresh)
}
