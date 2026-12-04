package middleware

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/config"
	"backend/internal/models"
	"backend/internal/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// testKeys returns a fresh RSA key pair as PEM: signing (private), validating (public).
func testKeys(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	priv := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	pubBytes, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes})
	return string(priv), string(pub)
}

func TestRoleRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	signing, validating := testKeys(t)
	cfg := &config.Config{JwtSigningKey: signing, JwtValidatingKey: validating}
	otherSigning, _ := testKeys(t)

	tokenFor := func(key string, roles ...string) string {
		tok, err := utils.WriteJWT("rr@example.com", roles, uuid.New(), key, 60)
		require.NoError(t, err)
		return tok
	}

	for _, tc := range []struct {
		name     string
		cookie   string // "" sends no cookie
		wantCode int
		wantNext bool
	}{
		{"no cookie", "", http.StatusUnauthorized, false},
		{"malformed token", "not-a-jwt", http.StatusUnauthorized, false},
		{"token signed by another key", tokenFor(otherSigning, models.RoleAdmin), http.StatusUnauthorized, false},
		{"valid token without an allowed role", tokenFor(signing, "user", "member"), http.StatusUnauthorized, false},
		{"valid token with the first allowed role", tokenFor(signing, "user", models.RoleAdmin), http.StatusOK, true},
		{"valid token with the second allowed role", tokenFor(signing, "user", models.RoleEditor), http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextCalled := false
			engine := gin.New()
			engine.GET("/x", RoleRequired(cfg, models.RoleAdmin, models.RoleEditor), func(c *gin.Context) {
				nextCalled = true
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest("GET", "/x", nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: cfg.JWTCookieName(), Value: tc.cookie})
			}
			rec := httptest.NewRecorder()
			// An invalid token must abort and return before the role check
			// reads claims from it; without that return this panics.
			require.NotPanics(t, func() { engine.ServeHTTP(rec, req) })

			require.Equal(t, tc.wantCode, rec.Code, rec.Body.String())
			require.Equal(t, tc.wantNext, nextCalled)
		})
	}
}
