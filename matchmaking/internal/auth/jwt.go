// Package auth verifies RS256 JWTs and exposes the caller's identity.
//
// It knows nothing about queues, Redis, or matching — it answers exactly one
// question: who is making this request, if anyone.
//
// INVARIANT 2: user_id comes from the token's `sub` claim and nowhere else.
// models.JoinRequest deliberately has no user_id field; reading identity from
// the body would let any authenticated caller enqueue as anyone by editing one
// character, which makes verification theatre (04 §4.2).
package auth

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Anvesh-2095/blind-dating-app/matchmaking/internal/obs"
)

// minKeyBits rejects keys small enough to be forgeable. 1024-bit RSA is
// considered broken; this key is the only thing standing between the system and
// anyone minting their own identity, so boot is the right place to refuse.
const minKeyBits = 2048

// LoadPublicKey reads a PEM-encoded RSA public key from disk.
//
// Returns an error rather than exiting so main decides how to fail. Failing at
// boot is deliberate (04 §11.4): a deploy that dies visibly leaves the old
// version serving, whereas a service that starts healthy, passes readiness and
// then 401s every request is far worse.
//
// Accepts both PKIX/SPKI ("BEGIN PUBLIC KEY", what openssl emits by default)
// and PKCS#1 ("BEGIN RSA PUBLIC KEY"). Being handed the other encoding than the
// one you expected is common, and "failed to parse" is a miserable error to
// debug at 2am.
func LoadPublicKey(path string) (*rsa.PublicKey, error) {
	if path == "" {
		return nil, errors.New("jwt public key path is empty")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read jwt public key %s: %w", path, err)
	}

	// pem.Decode reports failure by returning nil, NOT by returning an error.
	// Unchecked, that becomes a nil dereference several lines later pointing at
	// entirely the wrong thing.
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("jwt public key %s is not PEM-encoded", path)
	}

	// Name the private-key mix-up explicitly. It is an easy mistake and the
	// generic parse failure below would not hint at the cause.
	if block.Type == "RSA PRIVATE KEY" || block.Type == "PRIVATE KEY" {
		return nil, fmt.Errorf(
			"jwt public key %s contains a PRIVATE key (%q) — this service must "+
				"never hold the signing key", path, block.Type)
	}

	pub, err := parsePublicKey(block)
	if err != nil {
		return nil, fmt.Errorf("parse jwt public key %s: %w", path, err)
	}

	if bits := pub.N.BitLen(); bits < minKeyBits {
		return nil, fmt.Errorf(
			"jwt public key %s is %d bits, minimum is %d", path, bits, minKeyBits)
	}
	return pub, nil
}

// parsePublicKey tries PKIX first, then PKCS#1.
//
// ParsePKIXPublicKey returns `any` and will happily hand back an ECDSA or
// Ed25519 key. The type assertion is not optional: without it a non-RSA key
// parses cleanly at boot and panics on the first request instead.
func parsePublicKey(block *pem.Block) (*rsa.PublicKey, error) {
	if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		pub, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("key is %T, want RSA (RS256 requires an RSA key)", parsed)
		}
		return pub, nil
	}

	pub, err := x509.ParsePKCS1PublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("not a valid PKIX or PKCS#1 public key (PEM type %q)", block.Type)
	}
	return pub, nil
}

// userIDKey is the context key under which the verified subject is stored.
//
// An unexported struct type, for the same reason as obs.loggerKey: context keys
// share one global key space and are compared with ==, so a string key can be
// silently clobbered by any other package that picked the same string. No other
// package can name this type, let alone construct one.
//
// Note this deliberately uses the request's context.Context rather than gin's
// c.Set(). gin.Context.Set takes a string key, so it cannot satisfy the
// package-private-key requirement at all. Storing on the request context also
// makes the identity reachable by any code holding a ctx — which is every
// method in store/ by convention — without passing *gin.Context down.
type userIDKey struct{}

// signingMethod is pinned, never read from the token.
//
// A JWT's header declares its own algorithm, and a verifier that trusts that
// field can be attacked: take the PUBLIC RS256 key (it is published), forge any
// claims, sign them with HMAC-SHA256 using those public key bytes as the shared
// secret, and set alg to HS256. A verifier accepting both algorithms looks up
// "the key", finds the RSA public key, uses it as an HMAC secret, and the
// signature validates. Total identity forgery from public information. `alg:
// none` is the same idea with the signature omitted entirely.
const signingMethod = "RS256"

// Middleware verifies the bearer token and stores the subject on the request
// context. Any failure aborts with 401 and an empty body.
//
// Order, per 04 §4.2: signature valid -> exp not passed -> sub present.
//
// The empty body is deliberate (AUTH_SERVICE_OVERVIEW.md rule 4): telling a
// caller WHY their token failed lets an attacker iterate. The reason is logged
// server-side instead, which also makes it the only way to diagnose a rejected
// token — so the logging is not optional.
func Middleware(pub *rsa.PublicKey) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		log := obs.FromContext(ctx)

		raw, err := bearerToken(c.GetHeader("Authorization"))
		if err != nil {
			log.Warn("auth rejected", "reason", err.Error())
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		token, err := jwt.Parse(raw, keyFunc(pub),
			// First line of defence: the library rejects any other alg before
			// keyFunc is even called.
			jwt.WithValidMethods([]string{signingMethod}),
			// golang-jwt validates exp only IF PRESENT. Without this, a token
			// carrying no exp claim at all would verify forever.
			jwt.WithExpirationRequired(),
		)
		if err != nil {
			log.Warn("auth rejected", "reason", "token invalid", "err", err.Error())
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		sub, err := token.Claims.GetSubject()
		if err != nil || strings.TrimSpace(sub) == "" {
			// INVARIANT 2: sub is the only legitimate source of identity. No
			// sub means no identity — never fall back to anything in the body.
			log.Warn("auth rejected", "reason", "missing or empty sub claim")
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		c.Request = c.Request.WithContext(context.WithValue(ctx, userIDKey{}, sub))
		c.Next()
	}
}

// keyFunc returns the verification key, refusing to hand it to a non-RSA
// signing method.
//
// This duplicates jwt.WithValidMethods on purpose. It is the backstop for the
// algorithm-confusion attack described on signingMethod: redundant while the
// parse options are correct, and the only thing standing between an attacker
// and a forged identity if they are ever loosened. One missing check here is a
// total compromise, so it is checked twice.
func keyFunc(pub *rsa.PublicKey) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method %v, want RSA", t.Header["alg"])
		}
		return pub, nil
	}
}

// bearerToken pulls the credential out of an Authorization header.
//
// RFC 6750 makes the scheme case-insensitive, so "bearer" is as valid as
// "Bearer" and rejecting it would be a real interop bug.
func bearerToken(header string) (string, error) {
	if header == "" {
		return "", errors.New("no Authorization header")
	}

	scheme, credential, found := strings.Cut(header, " ")
	if !found {
		return "", errors.New("malformed Authorization header")
	}
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("unsupported auth scheme %q, want Bearer", scheme)
	}

	credential = strings.TrimSpace(credential)
	if credential == "" {
		return "", errors.New("empty bearer token")
	}
	return credential, nil
}

// UserID returns the verified subject stored by Middleware.
//
// The bool is false when no verified identity is present, which can only happen
// on a route the middleware does not cover. Callers must treat false as 401
// rather than substituting a default — INVARIANT 2 again.
func UserID(c *gin.Context) (string, bool) {
	id, ok := c.Request.Context().Value(userIDKey{}).(string)
	return id, ok && id != ""
}
