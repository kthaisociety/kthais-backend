package handlers

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/models"
	"backend/internal/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSortSponsorEvents(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	at := func(name string, days int) models.SponsorEvent {
		return models.SponsorEvent{Name: name, StartAt: now.AddDate(0, 0, days)}
	}
	events := []models.SponsorEvent{
		at("last year", -365), at("in a month", 30), at("last week", -7), at("tomorrow", 1),
	}
	sortSponsorEvents(events, now)

	names := make([]string, len(events))
	for i, e := range events {
		names[i] = e.Name
	}
	require.Equal(t, []string{"tomorrow", "in a month", "last week", "last year"}, names)
}

func TestSponsorActivityRequiresAdmin(t *testing.T) {
	jwtKey := generateTestJWTKey(t)
	cfg := &config.Config{JwtSigningKey: jwtKey, JwtValidatingKey: jwtKey}
	engine := newSponsorTestEngine(NewSponsorHandler(nil, cfg))
	member := testJWTCookie(t, cfg, []string{"user", "member"})

	id, eventID, photoID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	base := "/api/v1/admin/sponsors/" + id + "/events"
	routes := []struct{ method, path string }{
		{"POST", base},
		{"PATCH", base + "/" + eventID},
		{"DELETE", base + "/" + eventID},
		{"POST", base + "/" + eventID + "/photos"},
		{"DELETE", base + "/" + eventID + "/photos/" + photoID},
	}
	for _, r := range routes {
		rec := doJSONRequest(t, engine, r.method, r.path, nil, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "anonymous %s %s", r.method, r.path)
		rec = doJSONRequest(t, engine, r.method, r.path, nil, member)
		// The role check answers 401 for a non-admin too, as for the other
		// sponsor admin routes.
		require.Equal(t, http.StatusUnauthorized, rec.Code, "non-admin %s %s", r.method, r.path)
	}
}

// doEventPhotoUpload posts a multipart photo form for an event.
func doEventPhotoUpload(t *testing.T, engine *gin.Engine, sponsorID, eventID uuid.UUID, photo []byte, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("photo", "photo.png")
	require.NoError(t, err)
	_, err = part.Write(photo)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest("POST", "/api/v1/admin/sponsors/"+sponsorID.String()+"/events/"+eventID.String()+"/photos", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func TestSponsorActivityLifecycle(t *testing.T) {
	db, cfg := newSponsorTestDB(t)

	store := newMemBlobStore()
	h := NewSponsorHandler(db, cfg)
	h.openBlobStore = func() (utils.BlobStore, error) { return store, nil }
	engine := newSponsorTestEngine(h)
	admin := testJWTCookie(t, cfg, []string{"user", "member", "admin"})

	create := func(t *testing.T, name string) models.Sponsor {
		t.Helper()
		rec := doSponsorUpload(t, engine, map[string]string{"name": name}, testPNG, admin)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var body struct{ Sponsor models.Sponsor }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body.Sponsor
	}
	activity := func(t *testing.T, s models.Sponsor) sponsorActivityResponse {
		t.Helper()
		rec := doJSONRequest(t, engine, "GET", "/api/v1/sponsors/"+s.Id.String()+"/activity", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body sponsorActivityResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}
	link := func(t *testing.T, s models.Sponsor, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		return doJSONRequest(t, engine, "POST", "/api/v1/admin/sponsors/"+s.Id.String()+"/events", body, admin)
	}
	linkOK := func(t *testing.T, s models.Sponsor, lumaID, name string, start time.Time) models.SponsorEvent {
		t.Helper()
		rec := link(t, s, map[string]any{
			"lumaEventId": lumaID, "name": name, "startAt": start,
			"coverUrl": "https://images.lumacdn.com/cover.png", "url": "https://lu.ma/" + lumaID,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var body struct{ Event sponsorEventResponse }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body.Event.SponsorEvent
	}
	photoPath := func(s models.Sponsor, e models.SponsorEvent, photoID uuid.UUID) string {
		return "/api/v1/sponsors/" + s.Id.String() + "/events/" + e.Id.String() + "/photos/" + photoID.String()
	}

	acme := create(t, "Acme")
	other := create(t, "Other")
	storedLogos := store.len()

	t.Run("a new sponsor has no activity, as empty arrays", func(t *testing.T) {
		rec := doJSONRequest(t, engine, "GET", "/api/v1/sponsors/"+acme.Id.String()+"/activity", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{"events": [], "jobs": []}`, rec.Body.String())
	})

	now := time.Now()
	past := linkOK(t, acme, "evt-past", "Past workshop", now.AddDate(0, -2, 0))
	recent := linkOK(t, acme, "evt-recent", "Recent talk", now.AddDate(0, 0, -3))
	upcoming := linkOK(t, acme, "evt-upcoming", "Upcoming hackathon", now.AddDate(0, 1, 0))

	t.Run("events come upcoming first, then most recent first", func(t *testing.T) {
		events := activity(t, acme).Events
		require.Len(t, events, 3)
		require.Equal(t, []string{upcoming.Name, recent.Name, past.Name},
			[]string{events[0].Name, events[1].Name, events[2].Name})
		require.Equal(t, "https://images.lumacdn.com/cover.png", events[0].CoverUrl)
		require.Equal(t, []sponsorEventPhotoResponse{}, events[0].Photos)
	})

	t.Run("an event's description is saved on link and changed by edit", func(t *testing.T) {
		rec := link(t, acme, map[string]any{"lumaEventId": "evt-described", "name": "Described", "startAt": now,
			"description": "  From Luma.  "})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var body struct{ Event sponsorEventResponse }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, "From Luma.", body.Event.Description)

		path := "/api/v1/admin/sponsors/" + acme.Id.String() + "/events/" + body.Event.Id.String()
		rec = doJSONRequest(t, engine, "PATCH", path, map[string]any{"description": "Edited."}, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var saved models.SponsorEvent
		require.NoError(t, db.Where("id = ?", body.Event.Id).First(&saved).Error)
		require.Equal(t, "Edited.", saved.Description)

		rec = doJSONRequest(t, engine, "PATCH", path, map[string]any{"description": strings.Repeat("a", 1001)}, admin)
		require.Equal(t, http.StatusBadRequest, rec.Code)

		rec = doJSONRequest(t, engine, "PATCH",
			"/api/v1/admin/sponsors/"+other.Id.String()+"/events/"+body.Event.Id.String(),
			map[string]any{"description": "Wrong sponsor"}, admin)
		require.Equal(t, http.StatusNotFound, rec.Code, "an event can't be edited through another sponsor")

		rec = doJSONRequest(t, engine, "DELETE", path, nil, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("linking an event twice is a conflict", func(t *testing.T) {
		rec := link(t, acme, map[string]any{"lumaEventId": "evt-past", "name": "Again", "startAt": now})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	})

	t.Run("the same event can be linked to two sponsors", func(t *testing.T) {
		linkOK(t, other, "evt-past", "Past workshop", past.StartAt)
	})

	t.Run("bad event links are refused", func(t *testing.T) {
		cases := []map[string]any{
			{"name": "No id", "startAt": now},
			{"lumaEventId": "evt-x", "startAt": now},
			{"lumaEventId": "evt-x", "name": "No start"},
			{"lumaEventId": "evt-x", "name": "Bad cover", "startAt": now, "coverUrl": "javascript:alert(1)"},
		}
		for _, body := range cases {
			rec := link(t, acme, body)
			require.Equal(t, http.StatusBadRequest, rec.Code, "body %v: %s", body, rec.Body.String())
		}
	})

	var photoID uuid.UUID
	t.Run("photos are added, listed and served", func(t *testing.T) {
		rec := doEventPhotoUpload(t, engine, acme.Id, past.Id, testPNG, admin)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var body struct{ Photo sponsorEventPhotoResponse }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		photoID = body.Photo.Id

		events := activity(t, acme).Events
		require.Equal(t, []sponsorEventPhotoResponse{{Id: photoID}}, events[2].Photos)

		rec = doJSONRequest(t, engine, "GET", photoPath(acme, past, photoID), nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "image/png", rec.Header().Get("Content-Type"))
	})

	t.Run("SVG is not accepted as a photo", func(t *testing.T) {
		rec := doEventPhotoUpload(t, engine, acme.Id, past.Id, testSVG, admin)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("a photo can't be reached through another event", func(t *testing.T) {
		rec := doJSONRequest(t, engine, "GET", photoPath(acme, recent, photoID), nil, nil)
		require.Equal(t, http.StatusNotFound, rec.Code)
		rec = doJSONRequest(t, engine, "GET", photoPath(other, past, photoID), nil, nil)
		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("an event holds at most 10 photos", func(t *testing.T) {
		for i := 1; i < maxSponsorEventPhotos; i++ {
			rec := doEventPhotoUpload(t, engine, acme.Id, recent.Id, testPNG, admin)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		}
		rec := doEventPhotoUpload(t, engine, acme.Id, recent.Id, testPNG, admin)
		require.Equal(t, http.StatusCreated, rec.Code, "the 10th photo still fits")
		rec = doEventPhotoUpload(t, engine, acme.Id, recent.Id, testPNG, admin)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	})

	t.Run("deleting a photo removes it from storage", func(t *testing.T) {
		before := store.len()
		rec := doJSONRequest(t, engine, "DELETE", "/api/v1/admin"+photoPath(acme, past, photoID)[len("/api/v1"):], nil, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, before-1, store.len())
		rec = doJSONRequest(t, engine, "GET", photoPath(acme, past, photoID), nil, nil)
		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("unlinking an event removes its photos", func(t *testing.T) {
		before := store.len()
		rec := doJSONRequest(t, engine, "DELETE",
			"/api/v1/admin/sponsors/"+acme.Id.String()+"/events/"+recent.Id.String(), nil, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, before-maxSponsorEventPhotos, store.len())
		require.Len(t, activity(t, acme).Events, 2)
	})

	t.Run("jobs of the linked company show while open", func(t *testing.T) {
		company := models.Company{Id: uuid.New(), Name: "Acme AB", Description: "", WebsiteUrl: ""}
		require.NoError(t, db.Create(&company).Error)
		open := models.JobListing{Id: uuid.New(), Name: "ML engineer", Description: "-", Location: "Stockholm",
			JobType: "Full-time", CompanyId: company.Id, StartDate: now.AddDate(0, 0, -5), EndDate: now.AddDate(0, 1, 0)}
		closed := models.JobListing{Id: uuid.New(), Name: "Old internship", Description: "-", Location: "Stockholm",
			JobType: "Internship", CompanyId: company.Id, StartDate: now.AddDate(-1, 0, 0), EndDate: now.AddDate(0, 0, -1)}
		require.NoError(t, db.Create(&open).Error)
		require.NoError(t, db.Create(&closed).Error)

		edit := func(companyID any) *httptest.ResponseRecorder {
			body := map[string]any{"name": "Acme", "websiteUrl": "", "description": "", "showInColour": false}
			if companyID != nil {
				body["companyId"] = companyID
			}
			return doJSONRequest(t, engine, "PATCH", "/api/v1/admin/sponsors/"+acme.Id.String(), body, admin)
		}

		require.Empty(t, activity(t, acme).Jobs, "no company linked yet")

		rec := edit(uuid.NewString())
		require.Equal(t, http.StatusBadRequest, rec.Code, "an unknown company is refused")
		rec = edit("not-a-uuid")
		require.Equal(t, http.StatusBadRequest, rec.Code)

		rec = edit(company.Id.String())
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		jobs := activity(t, acme).Jobs
		require.Len(t, jobs, 1)
		require.Equal(t, "ML engineer", jobs[0].Title)

		rec = edit(nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, activity(t, acme).Jobs, 1, "leaving companyId out keeps the link")

		rec = edit("")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Empty(t, activity(t, acme).Jobs, `"" removes the link`)
	})

	t.Run("deleting a sponsor removes its events and photos", func(t *testing.T) {
		rec := doEventPhotoUpload(t, engine, acme.Id, upcoming.Id, testPNG, admin)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		rec = doJSONRequest(t, engine, "DELETE", "/api/v1/admin/sponsors/"+acme.Id.String(), nil, admin)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var left int64
		require.NoError(t, db.Model(&models.SponsorEvent{}).Where("sponsor_id = ?", acme.Id).Count(&left).Error)
		require.Zero(t, left)
		require.NoError(t, db.Model(&models.SponsorEventPhoto{}).Count(&left).Error)
		require.Zero(t, left)
		require.Equal(t, storedLogos-1, store.len(), "only Other's logo should be left")
		require.Len(t, activity(t, other).Events, 1, "Other's link to the shared event stays")
	})
}

func TestSponsorNewActivity(t *testing.T) {
	db, cfg := newSponsorTestDB(t)
	h := NewSponsorHandler(db, cfg)
	now := time.Now()

	sponsor := func(name string, companyID *uuid.UUID) models.Sponsor {
		s := models.Sponsor{Id: uuid.New(), Name: name, CompanyId: companyID}
		require.NoError(t, db.Create(&s).Error)
		return s
	}
	event := func(s models.Sponsor, start time.Time) {
		e := models.SponsorEvent{Id: uuid.New(), SponsorId: s.Id, LumaEventId: uuid.NewString(), Name: "Event", StartAt: start}
		require.NoError(t, db.Create(&e).Error)
	}
	company := func() *uuid.UUID {
		c := models.Company{Id: uuid.New(), Name: uuid.NewString()}
		require.NoError(t, db.Create(&c).Error)
		return &c.Id
	}
	job := func(companyID *uuid.UUID, posted, ends time.Time) {
		j := models.JobListing{Id: uuid.New(), Name: "Job", Description: "-", Location: "Stockholm", JobType: "Full-time",
			CompanyId: *companyID, StartDate: posted, EndDate: ends}
		j.CreatedAt = posted
		require.NoError(t, db.Create(&j).Error)
	}

	quiet := sponsor("Nothing linked", nil)

	upcoming := sponsor("Upcoming event", nil)
	event(upcoming, now.AddDate(0, 0, 7))

	pastOnly := sponsor("Only past events", nil)
	event(pastOnly, now.AddDate(0, 0, -7))

	recentJob := company()
	job(recentJob, now.AddDate(0, 0, -10), now.AddDate(0, 1, 0))
	withRecentJob := sponsor("Job posted 10 days ago", recentJob)

	oldJob := company()
	job(oldJob, now.AddDate(0, 0, -40), now.AddDate(0, 1, 0))
	withOldJob := sponsor("Job posted 40 days ago", oldJob)

	closedJob := company()
	job(closedJob, now.AddDate(0, 0, -5), now.AddDate(0, 0, -1))
	withClosedJob := sponsor("Recent job, already closed", closedJob)

	noJobs := sponsor("Company without jobs", company())

	sponsors := []models.Sponsor{quiet, upcoming, pastOnly, withRecentJob, withOldJob, withClosedJob, noJobs}
	require.NoError(t, h.summariseActivity(sponsors, now))

	got := map[string]bool{}
	for _, s := range sponsors {
		got[s.Name] = s.NewActivity
	}
	require.Equal(t, 1, sponsors[1].EventCount, "upcoming event counted")
	require.Equal(t, 1, sponsors[2].EventCount, "past events count too")
	require.Equal(t, 0, sponsors[0].EventCount)
	require.Equal(t, 1, sponsors[3].OpenJobCount)
	require.Equal(t, 1, sponsors[4].OpenJobCount, "an old job still counts while open")
	require.Equal(t, 0, sponsors[5].OpenJobCount, "a closed job doesn't count")
	require.Equal(t, []int{0, 1, 0, 1, 1, 0, 0}, []int{
		sponsors[0].NewActivityCount, sponsors[1].NewActivityCount, sponsors[2].NewActivityCount,
		sponsors[3].NewActivityCount, sponsors[4].NewActivityCount, sponsors[5].NewActivityCount,
		sponsors[6].NewActivityCount,
	}, "new things: upcoming events plus open jobs")

	t.Run("upcoming events and open jobs add up", func(t *testing.T) {
		busyCompany := company()
		job(busyCompany, now.AddDate(0, 0, -2), now.AddDate(0, 1, 0))
		job(busyCompany, now.AddDate(0, 0, -40), now.AddDate(0, 1, 0)) // old, but open: counts
		busy := sponsor("Busy", busyCompany)
		event(busy, now.AddDate(0, 0, 3))
		event(busy, now.AddDate(0, 0, 30))
		event(busy, now.AddDate(0, 0, -3)) // past, not new
		list := []models.Sponsor{busy}
		require.NoError(t, h.summariseActivity(list, now))
		require.Equal(t, 4, list[0].NewActivityCount, "2 upcoming events + 2 open jobs")
		require.True(t, list[0].NewActivity)
	})
	require.Equal(t, map[string]bool{
		"Nothing linked":             false,
		"Upcoming event":             true,
		"Only past events":           false,
		"Job posted 10 days ago":     true,
		"Job posted 40 days ago":     true, // any open job counts, however old
		"Recent job, already closed": false,
		"Company without jobs":       false,
	}, got)

	t.Run("the list endpoint includes it", func(t *testing.T) {
		engine := newSponsorTestEngine(h)
		rec := doJSONRequest(t, engine, "GET", "/api/v1/sponsors", nil, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var listed []map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
		byName := map[string]any{}
		for _, s := range listed {
			byName[s["name"].(string)] = s["newActivity"]
		}
		require.Equal(t, true, byName["Upcoming event"])
		require.Equal(t, false, byName["Nothing linked"])
	})
}
