package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/mr-tron/base58"
	"github.com/stretchr/testify/require"
)

const testPath = "/invoke/Greeter/greet"

type testKey struct {
	id   string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return testKey{id: "publickeyv1_" + base58.Encode(pub), pub: pub, priv: priv}
}

// validClaims returns the claims the Restate server puts in a v1 identity
// token: aud is the request path, and nbf/iat/exp sit around the current time.
func validClaims(aud any) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"aud": aud,
		"nbf": now.Add(-60 * time.Second).Unix(),
		"iat": now.Unix(),
		"exp": now.Add(60 * time.Second).Unix(),
	}
}

func withClaim(claims jwt.MapClaims, name string, value any) jwt.MapClaims {
	claims[name] = value
	return claims
}

func withoutClaim(claims jwt.MapClaims, name string) jwt.MapClaims {
	delete(claims, name)
	return claims
}

// signWith signs claims with priv using EdDSA and sets the kid header,
// the same way the Restate server signs requests.
func signWith(t *testing.T, priv ed25519.PrivateKey, kid any, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	if kid != nil {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(priv)
	require.NoError(t, err)
	return signed
}

func (k testKey) sign(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	return signWith(t, k.priv, k.id, claims)
}

// rawToken builds a token from arbitrary header and claims, with a dummy
// signature, for cases the jwt library refuses to sign.
func rawToken(t *testing.T, header map[string]any, claims jwt.MapClaims) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(header) + "." + enc(claims) + "." + base64.RawURLEncoding.EncodeToString([]byte("signature"))
}

// replaceSegment swaps one of the three dot-separated parts of a token.
func replaceSegment(token string, index int, segment string) string {
	parts := strings.Split(token, ".")
	parts[index] = segment
	return strings.Join(parts, ".")
}

func v1Headers(token string) map[string][]string {
	return map[string][]string{
		SIGNATURE_SCHEME_HEADER: {string(SchemeV1)},
		JWT_HEADER:              {token},
	}
}

func TestParseKeySetV1(t *testing.T) {
	key1 := newTestKey(t)
	key2 := newTestKey(t)

	t.Run("valid keys", func(t *testing.T) {
		keySet, err := ParseKeySetV1([]string{key1.id, key2.id})
		require.NoError(t, err)
		require.Len(t, keySet, 2)
		require.Equal(t, key1.pub, keySet[key1.id])
		require.Equal(t, key2.pub, keySet[key2.id])
	})

	t.Run("no keys", func(t *testing.T) {
		keySet, err := ParseKeySetV1(nil)
		require.NoError(t, err)
		require.Empty(t, keySet)
	})

	tests := []struct {
		name        string
		key         string
		errContains string
	}{
		{
			name:        "empty string",
			key:         "",
			errContains: "must start with 'publickeyv1_'",
		},
		{
			name:        "missing prefix",
			key:         base58.Encode(key1.pub),
			errContains: "must start with 'publickeyv1_'",
		},
		{
			name:        "wrong prefix version",
			key:         "publickeyv2_" + base58.Encode(key1.pub),
			errContains: "must start with 'publickeyv1_'",
		},
		{
			name:        "prefix only",
			key:         "publickeyv1_",
			errContains: "must be valid base58",
		},
		{
			// 0, O, I and l are not in the base58 alphabet
			name:        "invalid base58",
			key:         "publickeyv1_0OIl",
			errContains: "must be valid base58",
		},
		{
			name:        "key too short",
			key:         "publickeyv1_" + base58.Encode(key1.pub[:ed25519.PublicKeySize-1]),
			errContains: "must have exactly 32 bytes, found 31",
		},
		{
			name:        "key too long",
			key:         "publickeyv1_" + base58.Encode(append(slices.Clone(key1.pub), 0x01)),
			errContains: "must have exactly 32 bytes, found 33",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// a single bad key fails the whole set, even next to a good one
			keySet, err := ParseKeySetV1([]string{key1.id, tt.key})
			require.ErrorContains(t, err, tt.errContains)
			require.Nil(t, keySet)
		})
	}
}

func TestValidateRequestIdentity(t *testing.T) {
	key := newTestKey(t)
	secondKey := newTestKey(t)
	unknownKey := newTestKey(t)

	keySet, err := ParseKeySetV1([]string{key.id, secondKey.id})
	require.NoError(t, err)

	now := time.Now()
	validToken := key.sign(t, validClaims(testPath))
	validParts := strings.Split(validToken, ".")

	// claims for another path, used to swap the payload of a signed token
	otherClaims, err := json.Marshal(validClaims("/invoke/Greeter/other"))
	require.NoError(t, err)

	// change the first character of the signature, which always changes the decoded bytes
	tamperedSignature := []byte(validParts[2])
	if tamperedSignature[0] == 'A' {
		tamperedSignature[0] = 'B'
	} else {
		tamperedSignature[0] = 'A'
	}

	hmacToken := jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims(testPath))
	hmacToken.Header["kid"] = key.id
	// the public key bytes as HMAC secret: the classic algorithm confusion attack
	hs256Token, err := hmacToken.SignedString([]byte(key.pub))
	require.NoError(t, err)

	noneToken := jwt.NewWithClaims(jwt.SigningMethodNone, validClaims(testPath))
	noneToken.Header["kid"] = key.id
	unsignedToken, err := noneToken.SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)

	tests := []struct {
		name    string
		headers map[string][]string
		// errIs and errContains are both checked when set; no error is expected when both are empty
		errIs       error
		errContains string
	}{
		// valid requests
		{
			name:    "valid token",
			headers: v1Headers(validToken),
		},
		{
			name:    "valid token signed with another key in the key set",
			headers: v1Headers(secondKey.sign(t, validClaims(testPath))),
		},
		{
			name:    "audience list containing the path",
			headers: v1Headers(key.sign(t, validClaims([]string{"/discover", testPath}))),
		},

		// signature scheme header
		{
			name:    "no headers",
			headers: map[string][]string{},
			errIs:   errMissingIdentity,
		},
		{
			name: "JWT without scheme header",
			headers: map[string][]string{
				JWT_HEADER: {validToken},
			},
			errIs: errMissingIdentity,
		},
		{
			name: "unsigned scheme",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {string(SchemeUnsigned)},
			},
			errIs: errMissingIdentity,
		},
		{
			name: "unsigned scheme with a valid JWT",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {string(SchemeUnsigned)},
				JWT_HEADER:              {validToken},
			},
			errIs: errMissingIdentity,
		},
		{
			name: "unknown scheme",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {"v2"},
				JWT_HEADER:              {validToken},
			},
			errContains: "unexpected signature scheme v2",
		},
		{
			name: "empty scheme",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {""},
				JWT_HEADER:              {validToken},
			},
			errContains: "unexpected signature scheme",
		},
		{
			name: "scheme header with two values",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {string(SchemeV1), string(SchemeV1)},
				JWT_HEADER:              {validToken},
			},
			errContains: "unexpected multi-value signature scheme header",
		},

		// JWT header
		{
			name: "v1 scheme without JWT header",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {string(SchemeV1)},
			},
			errContains: "v1 signature scheme expects the following headers: [X-Restate-Jwt-V1]",
		},
		{
			name: "JWT header with two values",
			headers: map[string][]string{
				SIGNATURE_SCHEME_HEADER: {string(SchemeV1)},
				JWT_HEADER:              {validToken, validToken},
			},
			errContains: "unexpected multi-value JWT header",
		},
		{
			name:    "empty JWT",
			headers: v1Headers(""),
			errIs:   jwt.ErrTokenMalformed,
		},
		{
			name:    "malformed JWT",
			headers: v1Headers("not-a-jwt"),
			errIs:   jwt.ErrTokenMalformed,
		},

		// key and signature
		{
			name:    "signed with a key that does not match the kid",
			headers: v1Headers(signWith(t, unknownKey.priv, key.id, validClaims(testPath))),
			errIs:   jwt.ErrTokenSignatureInvalid,
		},
		{
			name:        "kid not in the key set",
			headers:     v1Headers(unknownKey.sign(t, validClaims(testPath))),
			errIs:       jwt.ErrTokenUnverifiable,
			errContains: "is not present in key set",
		},
		{
			name:        "missing kid",
			headers:     v1Headers(signWith(t, key.priv, nil, validClaims(testPath))),
			errIs:       jwt.ErrTokenUnverifiable,
			errContains: "missing 'kid' header field",
		},
		{
			name:        "kid is not a string",
			headers:     v1Headers(signWith(t, key.priv, 42, validClaims(testPath))),
			errIs:       jwt.ErrTokenUnverifiable,
			errContains: "'kid' header field was not a string",
		},
		{
			name:    "claims changed after signing",
			headers: v1Headers(replaceSegment(validToken, 1, base64.RawURLEncoding.EncodeToString(otherClaims))),
			errIs:   jwt.ErrTokenSignatureInvalid,
		},
		{
			name:    "signature changed",
			headers: v1Headers(replaceSegment(validToken, 2, string(tamperedSignature))),
			errIs:   jwt.ErrTokenSignatureInvalid,
		},
		{
			name:    "signature removed",
			headers: v1Headers(replaceSegment(validToken, 2, "")),
			errIs:   jwt.ErrTokenSignatureInvalid,
		},

		// algorithm
		{
			name:        "HS256 token signed with the public key",
			headers:     v1Headers(hs256Token),
			errIs:       jwt.ErrTokenSignatureInvalid,
			errContains: "signing method HS256 is invalid",
		},
		{
			name:        "alg none",
			headers:     v1Headers(unsignedToken),
			errIs:       jwt.ErrTokenSignatureInvalid,
			errContains: "signing method none is invalid",
		},
		{
			name:    "unknown alg",
			headers: v1Headers(rawToken(t, map[string]any{"alg": "XYZ", "typ": "JWT", "kid": key.id}, validClaims(testPath))),
			errIs:   jwt.ErrTokenUnverifiable,
		},

		// audience
		{
			name:    "token for another path",
			headers: v1Headers(key.sign(t, validClaims("/invoke/Greeter/other"))),
			errIs:   jwt.ErrTokenInvalidAudience,
		},
		{
			name:    "token for a parent path",
			headers: v1Headers(key.sign(t, validClaims("/invoke/Greeter"))),
			errIs:   jwt.ErrTokenInvalidAudience,
		},
		{
			name:    "missing audience",
			headers: v1Headers(key.sign(t, withoutClaim(validClaims(testPath), "aud"))),
			errIs:   jwt.ErrTokenRequiredClaimMissing,
		},

		// time claims
		{
			name:    "expired token",
			headers: v1Headers(key.sign(t, withClaim(validClaims(testPath), "exp", now.Add(-time.Second).Unix()))),
			errIs:   jwt.ErrTokenExpired,
		},
		{
			name:    "missing exp",
			headers: v1Headers(key.sign(t, withoutClaim(validClaims(testPath), "exp"))),
			errIs:   jwt.ErrTokenRequiredClaimMissing,
		},
		{
			name:    "nbf in the future",
			headers: v1Headers(key.sign(t, withClaim(validClaims(testPath), "nbf", now.Add(time.Minute).Unix()))),
			errIs:   jwt.ErrTokenNotValidYet,
		},
		{
			name:        "missing nbf",
			headers:     v1Headers(key.sign(t, withoutClaim(validClaims(testPath), "nbf"))),
			errContains: "'nbf' claim is missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRequestIdentity(keySet, testPath, tt.headers)
			if tt.errIs == nil && tt.errContains == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if tt.errIs != nil {
				require.ErrorIs(t, err, tt.errIs)
			}
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
			}
		})
	}
}

// The server passes request.Header straight through, so the header names
// must match what http.Header stores, whatever case the client sent.
func TestValidateRequestIdentityHTTPHeader(t *testing.T) {
	key := newTestKey(t)
	keySet, err := ParseKeySetV1([]string{key.id})
	require.NoError(t, err)

	headers := http.Header{}
	headers.Set("x-restate-signature-scheme", "v1")
	headers.Set("x-restate-jwt-v1", key.sign(t, validClaims(testPath)))

	require.NoError(t, ValidateRequestIdentity(keySet, testPath, headers))
}
