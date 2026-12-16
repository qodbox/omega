package auth

import (
	"errors"

	"github.com/golang-jwt/jwt/v5"
)

var (
	ErrMalformed = errors.New("auth: malformed token")
	ErrSignature = errors.New("auth: bad signature")
	ErrExpired   = errors.New("auth: token expired")
	ErrKind      = errors.New("auth: wrong token kind")

	// ErrRevoked is a valid access token whose account is gone or whose token
	// version was bumped since it was signed.
	ErrRevoked = errors.New("auth: token revoked")
)

const (
	KindAccess  = "access"
	KindRefresh = "refresh"
)

var method = jwt.SigningMethodHS256

type Claims struct {
	Kind string `json:"typ"`
	Role string `json:"role,omitempty"`

	// Version is the account's token version when the token was signed. Bumping
	// users.token_version (sign out everywhere, password change) makes every
	// access token signed before it unusable at once, instead of at expiry.
	Version uint64 `json:"tv,omitempty"`

	// Family ties a refresh token to the login it descends from. Replaying a
	// refresh token that was already rotated revokes the whole family.
	Family string `json:"fam,omitempty"`

	// Since is when the login a refresh token descends from started (unix
	// seconds). It is carried from rotation to rotation, so a login has an
	// absolute lifetime (Config.MaxSession) however often it is refreshed.
	Since int64 `json:"fst,omitempty"`
	jwt.RegisteredClaims
}

func Sign(secret []byte, claims Claims) (string, error) {
	return jwt.NewWithClaims(method, claims).SignedString(secret)
}

// Verify checks a token's signature (HS256 only: the algorithm is pinned, so
// "none" or a token of another algorithm is refused), its expiry (required)
// and its kind.
func Verify(secret []byte, raw, kind string) (Claims, error) {
	return VerifyIssued(secret, raw, kind, "")
}

// VerifyIssued is Verify that also requires the iss claim to be issuer, when
// issuer is not empty: a token signed by another service that happens to
// share the secret is refused.
func VerifyIssued(secret []byte, raw, kind, issuer string) (Claims, error) {
	var claims Claims

	options := []jwt.ParserOption{
		jwt.WithValidMethods([]string{method.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
	}
	if issuer != "" {
		options = append(options, jwt.WithIssuer(issuer))
	}

	_, err := jwt.ParseWithClaims(raw, &claims,
		func(*jwt.Token) (any, error) { return secret, nil },
		options...,
	)
	if err != nil {
		return claims, translate(err)
	}

	if claims.Kind != kind {
		return claims, ErrKind
	}
	return claims, nil
}

func translate(err error) error {
	switch {
	case errors.Is(err, jwt.ErrTokenExpired), errors.Is(err, jwt.ErrTokenNotValidYet):
		return ErrExpired
	case errors.Is(err, jwt.ErrTokenSignatureInvalid), errors.Is(err, jwt.ErrTokenUnverifiable):
		return ErrSignature
	default:
		return ErrMalformed
	}
}
