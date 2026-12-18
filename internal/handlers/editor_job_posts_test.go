package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/database"
	"backend/internal/models"
	"backend/internal/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/joho/godotenv"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Needs local Postgres; skips without a .env.
func TestEditorManagesJobPostsAndCompanies(t *testing.T) {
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

	admin := mustCreateAdmin(t, db, cfg, "editor-jobs-admin@example.com")
	member := mustCreateNonAdminMember(t, db, "editor-jobs-member@example.com")
	company := models.Company{Id: uuid.New(), Name: "Editor Test Co", Description: "before", WebsiteUrl: "https://example.com"}
	require.NoError(t, db.Create(&company).Error)
	t.Cleanup(func() {
		db.Unscoped().Where("company_id = ?", company.Id).Delete(&models.JobListing{})
		db.Unscoped().Where("id = ?", company.Id).Delete(&models.Company{})
		for _, email := range []string{admin.email, member.email} {
			db.Where("email = ?", email).Unscoped().Delete(&models.Profile{})
			db.Where("email = ?", email).Unscoped().Delete(&models.User{})
		}
	})

	cookieFor := func(roles ...string) *http.Cookie {
		token, err := utils.WriteJWT(member.email, roles, member.userID, cfg.JwtSigningKey, 60)
		require.NoError(t, err)
		return &http.Cookie{Name: "jwt", Value: token}
	}
	editorCookie := cookieFor("user", "member", models.RoleEditor)
	// What the member carries after their Editor is revoked and they log in again.
	revokedCookie := cookieFor("user", "member")

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	api := engine.Group("/api/v1")
	NewCompanyHandler(db, cfg).Register(api)
	NewJobListingHandler(db, cfg).Register(api)

	serve := func(req *http.Request, cookie *http.Cookie) *httptest.ResponseRecorder {
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	doJSON := func(t *testing.T, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		return serve(req, cookie)
	}
	doForm := func(t *testing.T, method, path string, cookie *http.Cookie, fields map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			require.NoError(t, w.WriteField(k, v))
		}
		require.NoError(t, w.Close())
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", w.FormDataContentType())
		return serve(req, cookie)
	}
	publicJob := func(t *testing.T, id string) (int, models.JobListing) {
		t.Helper()
		rec := doJSON(t, "GET", "/api/v1/joblistings/job?id="+id, nil, nil)
		var jl models.JobListing
		if rec.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &jl))
		}
		return rec.Code, jl
	}

	t.Run("an Editor creates, edits and deletes a job post", func(t *testing.T) {
		rec := doJSON(t, "POST", "/api/v1/joblistings/admin/new", editorCookie, gin.H{
			"title":       "Editor Test Job",
			"description": "desc",
			"location":    "Stockholm",
			"jobType":     "Internship",
			"company":     company.Id.String(),
			"startdate":   time.Now(),
			"enddate":     time.Now().Add(24 * time.Hour),
		})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

		code, jl := publicJob(t, created.ID)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, company.Id, jl.CompanyId)

		rec = doJSON(t, "PUT", "/api/v1/joblistings/admin/update?id="+created.ID, editorCookie, gin.H{"title": "Edited Title"})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		_, jl = publicJob(t, created.ID)
		require.Equal(t, "Edited Title", jl.Name)

		rec = doJSON(t, "DELETE", "/api/v1/joblistings/admin/delete?id="+created.ID, editorCookie, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		code, _ = publicJob(t, created.ID)
		require.Equal(t, http.StatusNotFound, code)
	})

	t.Run("an Editor reaches company add and edits a company", func(t *testing.T) {
		// Adding needs a logo in object storage; a missing name proves the
		// request got past the role check to the handler.
		rec := doForm(t, "POST", "/api/v1/company/admin/addCompany", editorCookie, map[string]string{})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

		rec = doForm(t, "PUT", "/api/v1/company/admin/update", editorCookie, map[string]string{
			"id":          company.Id.String(),
			"description": "after",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got models.Company
		require.NoError(t, db.First(&got, "id = ?", company.Id).Error)
		require.Equal(t, "after", got.Description)
	})

	t.Run("an Editor cannot delete a company", func(t *testing.T) {
		rec := doJSON(t, "DELETE", "/api/v1/company/admin/delete?id="+company.Id.String(), editorCookie, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.NoError(t, db.First(&models.Company{}, "id = ?", company.Id).Error, "company must survive")
	})

	t.Run("an Admin keeps company delete", func(t *testing.T) {
		rec := doJSON(t, "DELETE", "/api/v1/company/admin/delete?id="+uuid.NewString(), admin.cookie, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, "admin must reach the handler")
	})

	t.Run("a revoked Editor is refused every action", func(t *testing.T) {
		for _, tc := range []struct{ method, path string }{
			{"POST", "/api/v1/joblistings/admin/new"},
			{"PUT", "/api/v1/joblistings/admin/update?id=" + uuid.NewString()},
			{"DELETE", "/api/v1/joblistings/admin/delete?id=" + uuid.NewString()},
			{"POST", "/api/v1/joblistings/admin/full"},
			{"POST", "/api/v1/company/admin/addCompany"},
			{"PUT", "/api/v1/company/admin/update"},
			{"DELETE", "/api/v1/company/admin/delete?id=" + company.Id.String()},
		} {
			rec := doJSON(t, tc.method, tc.path, revokedCookie, gin.H{})
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s must refuse a non-Editor", tc.method, tc.path)
		}
	})
}
