package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// writePEM writes a PEM block to a temp file and returns its path.
// t.TempDir is cleaned up automatically when the test finishes.
func writePEM(t *testing.T, blockType string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPublicKey_PKIX(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	got, err := LoadPublicKey(writePEM(t, "PUBLIC KEY", der))
	if err != nil {
		t.Fatalf("PKIX key should load: %v", err)
	}
	if got.N.Cmp(key.PublicKey.N) != 0 {
		t.Error("loaded key does not match the one written")
	}
}

// PKCS#1 is the older "BEGIN RSA PUBLIC KEY" encoding. Being handed this one
// instead of PKIX is common enough that the fallback is worth having.
func TestLoadPublicKey_PKCS1(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der := x509.MarshalPKCS1PublicKey(&key.PublicKey)

	if _, err := LoadPublicKey(writePEM(t, "RSA PUBLIC KEY", der)); err != nil {
		t.Fatalf("PKCS#1 key should load: %v", err)
	}
}

func TestLoadPublicKeyRejects(t *testing.T) {
	// A key too small to be safe.
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakDER, err := x509.MarshalPKIXPublicKey(&weak.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	// A valid key that is not RSA. ParsePKIXPublicKey parses this happily and
	// returns it as `any`; without the type assertion it would panic on the
	// first verification rather than failing at boot.
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	// A private key, handed over by mistake.
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privDER := x509.MarshalPKCS1PrivateKey(priv)

	cases := []struct {
		name      string
		path      string
		wantInErr string
	}{
		{
			name:      "empty path",
			path:      "",
			wantInErr: "empty",
		},
		{
			name:      "missing file",
			path:      filepath.Join(t.TempDir(), "nope.pem"),
			wantInErr: "read jwt public key",
		},
		{
			name:      "not PEM",
			path:      writeRaw(t, "this is not a PEM file"),
			wantInErr: "not PEM-encoded",
		},
		{
			name:      "private key by mistake",
			path:      writePEM(t, "RSA PRIVATE KEY", privDER),
			wantInErr: "PRIVATE key",
		},
		{
			name:      "ECDSA key, not RSA",
			path:      writePEM(t, "PUBLIC KEY", ecDER),
			wantInErr: "want RSA",
		},
		{
			name:      "key too small",
			path:      writePEM(t, "PUBLIC KEY", weakDER),
			wantInErr: "minimum is 2048",
		},
		{
			name:      "PEM but garbage payload",
			path:      writePEM(t, "PUBLIC KEY", []byte("not DER at all")),
			wantInErr: "not a valid PKIX or PKCS#1",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadPublicKey(c.path)
			if err == nil {
				t.Fatal("expected an error, got none")
			}
			if !strings.Contains(err.Error(), c.wantInErr) {
				t.Errorf("error %q should mention %q", err, c.wantInErr)
			}
		})
	}
}

func writeRaw(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "raw.pem")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// --- Middleware ---

func init() { gin.SetMode(gin.TestMode) }

// newRouter wires the middleware to a handler that echoes whatever identity
// UserID reports, so a 200 body proves the sub actually made it through.
func newRouter(pub *rsa.PublicKey) *gin.Engine {
	r := gin.New()
	r.GET("/protected", Middleware(pub), func(c *gin.Context) {
		id, ok := UserID(c)
		if !ok {
			c.String(http.StatusInternalServerError, "UserID reported no identity after auth passed")
			return
		}
		c.String(http.StatusOK, id)
	})
	return r
}

func call(t *testing.T, r *gin.Engine, authHeader string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func signRS256(t *testing.T, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMiddlewareAcceptsValidToken(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tok := signRS256(t, key, jwt.MapClaims{
		"sub": "3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071",
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	rec := call(t, newRouter(&key.PublicKey), "Bearer "+tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token should pass, got %d", rec.Code)
	}
	if got := rec.Body.String(); got != "3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071" {
		t.Errorf("UserID returned %q, want the sub claim", got)
	}
}

// TestMiddlewareRejects covers the six cases named in TASKS.md T2, plus the
// no-exp case that jwt.WithExpirationRequired exists for.
func TestMiddlewareRejects(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub := &key.PublicKey

	// THE ALGORITHM-CONFUSION ATTACK, constructed for real.
	//
	// The public key is public. An attacker marshals it, forges any claims they
	// like, signs with HMAC-SHA256 using those public key BYTES as the shared
	// secret, and sets alg to HS256. A verifier that accepts both algorithms
	// looks up "the key", finds the RSA public key, uses it as an HMAC secret,
	// and the signature validates — identity forged from public information.
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	confused, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "attacker-became-this-user",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(pubDER)
	if err != nil {
		t.Fatal(err)
	}

	// alg: none — same idea, signature omitted entirely.
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": "attacker",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		header string
	}{
		{"no header", ""},
		{"not bearer scheme", "Basic dXNlcjpwYXNz"},
		{"bearer with no token", "Bearer "},
		{"garbage token", "Bearer not-a-jwt"},

		{"expired", "Bearer " + signRS256(t, key, jwt.MapClaims{
			"sub": "u1",
			"exp": time.Now().Add(-time.Minute).Unix(),
		})},

		{"signed by the wrong key", "Bearer " + signRS256(t, other, jwt.MapClaims{
			"sub": "u1",
			"exp": time.Now().Add(time.Hour).Unix(),
		})},

		{"missing sub", "Bearer " + signRS256(t, key, jwt.MapClaims{
			"exp": time.Now().Add(time.Hour).Unix(),
		})},

		{"empty sub", "Bearer " + signRS256(t, key, jwt.MapClaims{
			"sub": "   ",
			"exp": time.Now().Add(time.Hour).Unix(),
		})},

		// Without jwt.WithExpirationRequired this token would verify forever.
		{"no exp claim at all", "Bearer " + signRS256(t, key, jwt.MapClaims{
			"sub": "u1",
		})},

		{"alg none", "Bearer " + unsigned},
		{"ALGORITHM CONFUSION: HS256 signed with the public key", "Bearer " + confused},
	}

	r := newRouter(pub)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := call(t, r, c.header)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (body %q)", rec.Code, rec.Body.String())
			}
			// Rule 4: never tell the caller why.
			if rec.Body.Len() != 0 {
				t.Errorf("401 body should be empty, got %q", rec.Body.String())
			}
		})
	}
}

// TestBearerSchemeIsCaseInsensitive — RFC 6750 makes the scheme
// case-insensitive, so rejecting "bearer" would be a real interop bug.
func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tok := signRS256(t, key, jwt.MapClaims{
		"sub": "u1",
		"exp": time.Now().Add(time.Hour).Unix(),
	})

	r := newRouter(&key.PublicKey)
	for _, scheme := range []string{"Bearer", "bearer", "BEARER", "BeArEr"} {
		if rec := call(t, r, scheme+" "+tok); rec.Code != http.StatusOK {
			t.Errorf("scheme %q should be accepted, got %d", scheme, rec.Code)
		}
	}
}

// TestUserIDWithoutMiddleware guards invariant 2 at the other end: on a route
// the middleware does not cover, UserID must report false rather than "".
// A caller that ignored the bool would otherwise enqueue under an empty ID.
func TestUserIDWithoutMiddleware(t *testing.T) {
	r := gin.New()
	r.GET("/open", func(c *gin.Context) {
		if _, ok := UserID(c); ok {
			c.String(http.StatusInternalServerError, "reported an identity with no middleware")
			return
		}
		c.String(http.StatusOK, "ok")
	})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/open", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
}
