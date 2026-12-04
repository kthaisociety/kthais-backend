package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"backend/internal/config"
	"backend/internal/database"
	"backend/internal/models"
	"backend/internal/utils"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Needs local Postgres; skips without a .env.
func TestEditorRoleGrantAndRevoke(t *testing.T) {
	envFile := "../../.env"
	if _, err := os.Stat(envFile); err != nil {
		t.Skip("skipping: no .env file present (this test needs local Postgres)")
	}
	require.NoError(t, godotenv.Load(envFile))

	cfg, err := config.LoadConfig()
	require.NoError(t, err)

	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s",
		cfg.Database.Host, cfg.Database.User, cfg.Database.Password, cfg.Database.DBName, cfg.Database.Port, cfg.Database.SSLMode)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Skipf("skipping: could not connect to Postgres: %v", err)
	}
	require.NoError(t, database.Migrate(db))

	admin := mustCreateAdmin(t, db, cfg, "editor-role-admin@example.com")
	otherAdmin := mustCreateAdmin(t, db, cfg, "editor-role-other-admin@example.com")
	member := mustCreateNonAdminMember(t, db, "editor-role-member@example.com")
	t.Cleanup(func() {
		for _, email := range []string{admin.email, otherAdmin.email, member.email} {
			db.Where("email = ?", email).Unscoped().Delete(&models.Profile{})
			db.Where("email = ?", email).Unscoped().Delete(&models.User{})
		}
	})

	editorToken, err := utils.WriteJWT(member.email, []string{"user", "member", models.RoleEditor}, member.userID, cfg.JwtSigningKey, 60)
	require.NoError(t, err)
	editorCookie := &http.Cookie{Name: "jwt", Value: editorToken}

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	api := engine.Group("/api/v1")
	NewAdminHandler(db, cfg).Register(api)
	NewProjectHandler(db, cfg).Register(api)
	NewCompanyHandler(db, cfg).Register(api)
	NewJobListingHandler(db, cfg).Register(api)

	do := func(t *testing.T, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	rolesOf := func(t *testing.T, email string) []string {
		t.Helper()
		var u models.User
		require.NoError(t, db.Where("email = ?", email).First(&u).Error)
		return u.Roles
	}

	t.Run("admin grants and revokes Editor", func(t *testing.T) {
		rec := do(t, "PUT", "/api/v1/admin/seteditor", admin.cookie, gin.H{"user_id": member.userID.String()})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rolesOf(t, member.email), models.RoleEditor)

		rec = do(t, "PUT", "/api/v1/admin/seteditor", admin.cookie, gin.H{"user_id": member.userID.String()})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, []string{"user", "member", models.RoleEditor}, rolesOf(t, member.email), "granting twice keeps one entry")

		rec = do(t, "PUT", "/api/v1/admin/unseteditor", admin.cookie, gin.H{"user_id": member.userID.String()})
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rolesOf(t, member.email), models.RoleEditor)
	})

	t.Run("Editor and admin are independent", func(t *testing.T) {
		rec := do(t, "PUT", "/api/v1/admin/seteditor", admin.cookie, gin.H{"user_id": otherAdmin.userID.String()})
		require.Equal(t, http.StatusOK, rec.Code)
		require.ElementsMatch(t, []string{"user", "member", "admin", models.RoleEditor}, rolesOf(t, otherAdmin.email))

		rec = do(t, "PUT", "/api/v1/admin/unseteditor", admin.cookie, gin.H{"user_id": otherAdmin.userID.String()})
		require.Equal(t, http.StatusOK, rec.Code)
		require.ElementsMatch(t, []string{"user", "member", "admin"}, rolesOf(t, otherAdmin.email),
			"revoking Editor from an Admin must leave them Admin")
	})

	t.Run("unknown or malformed user", func(t *testing.T) {
		rec := do(t, "PUT", "/api/v1/admin/seteditor", admin.cookie, gin.H{"user_id": "00000000-0000-0000-0000-000000000000"})
		require.Equal(t, http.StatusNotFound, rec.Code)
		rec = do(t, "PUT", "/api/v1/admin/seteditor", admin.cookie, gin.H{"user_id": "not-a-uuid"})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("an Editor gets no admin action", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{"PUT", "/api/v1/admin/seteditor"},
			{"PUT", "/api/v1/admin/setadmin"},
			{"GET", "/api/v1/admin/users"},
			{"POST", "/api/v1/projects"},
			{"POST", "/api/v1/company/admin/addCompany"},
			{"POST", "/api/v1/joblistings/admin/new"},
		} {
			rec := do(t, tc.method, tc.path, editorCookie, gin.H{"user_id": member.userID.String()})
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s must refuse an Editor", tc.method, tc.path)
		}
		require.NotContains(t, rolesOf(t, member.email), "admin")
	})

	t.Run("an Editor can read projects, job posts and companies", func(t *testing.T) {
		for _, path := range []string{"/api/v1/projects", "/api/v1/joblistings/all", "/api/v1/company/getAllCompanies"} {
			rec := do(t, "GET", path, editorCookie, nil)
			require.Equal(t, http.StatusOK, rec.Code, "GET %s", path)
		}
	})
}
