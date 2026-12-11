package handlers

// A sponsor's activity for its card: linked Luma events with photos, and
// its company's open jobs.

import (
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	maxSponsorEventPhotoBytes = 5 << 20 // 5 MiB
	// maxSponsorEventPhotoUploadBytes caps the whole upload request.
	maxSponsorEventPhotoUploadBytes  = maxSponsorEventPhotoBytes + 1<<20
	maxSponsorEventPhotos            = 10
	maxSponsorEventNameLength        = 200
	maxLumaEventIdLength             = 100
	maxSponsorEventDescriptionLength = 1000
)

var errSponsorEventPhotoTooLarge = errors.New("photo exceeds the size limit")

// sponsorEventPhotoTypes is sponsorLogoTypes without SVG.
var sponsorEventPhotoTypes = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"webp": "image/webp",
}

func (h *SponsorHandler) registerActivityRoutes(public, admin *gin.RouterGroup) {
	public.GET("/:id/activity", h.GetActivity)
	public.GET("/:id/events/:eventId/photos/:photoId", h.GetEventPhoto)

	admin.POST("/:id/events", h.LinkEvent)
	admin.PATCH("/:id/events/:eventId", h.UpdateEvent)
	admin.DELETE("/:id/events/:eventId", h.UnlinkEvent)
	admin.POST("/:id/events/:eventId/photos", h.AddEventPhoto)
	admin.DELETE("/:id/events/:eventId/photos/:photoId", h.DeleteEventPhoto)
}

type sponsorEventPhotoResponse struct {
	Id uuid.UUID `json:"id"`
}

type sponsorEventResponse struct {
	models.SponsorEvent
	Photos []sponsorEventPhotoResponse `json:"photos"`
}

type sponsorJobResponse struct {
	Id        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	JobType   string    `json:"jobType"`
	Location  string    `json:"location"`
	EndDate   time.Time `json:"endDate"`
	CreatedAt time.Time `json:"createdAt"`
}

type sponsorActivityResponse struct {
	Events []sponsorEventResponse `json:"events"`
	Jobs   []sponsorJobResponse   `json:"jobs"`
}

// GetActivity returns a sponsor's events (see sortSponsorEvents) and its
// company's open jobs, newest first. Both are always arrays, never null.
func (h *SponsorHandler) GetActivity(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}

	events := []models.SponsorEvent{}
	if err := h.db.Where("sponsor_id = ?", sponsor.Id).Find(&events).Error; err != nil {
		log.Printf("Failed to list events for sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sponsor activity"})
		return
	}
	sortSponsorEvents(events, time.Now())

	photosByEvent := map[uuid.UUID][]sponsorEventPhotoResponse{}
	if len(events) > 0 {
		eventIDs := make([]uuid.UUID, len(events))
		for i, e := range events {
			eventIDs[i] = e.Id
		}
		var photos []models.SponsorEventPhoto
		if err := h.db.Where("sponsor_event_id IN ?", eventIDs).
			Order("sort_order ASC, created_at ASC").Find(&photos).Error; err != nil {
			log.Printf("Failed to list event photos for sponsor %s: %v", sponsor.Id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sponsor activity"})
			return
		}
		for _, p := range photos {
			photosByEvent[p.SponsorEventId] = append(photosByEvent[p.SponsorEventId], sponsorEventPhotoResponse{Id: p.Id})
		}
	}

	resp := sponsorActivityResponse{
		Events: make([]sponsorEventResponse, len(events)),
		Jobs:   []sponsorJobResponse{},
	}
	for i, e := range events {
		photos := photosByEvent[e.Id]
		if photos == nil {
			photos = []sponsorEventPhotoResponse{}
		}
		resp.Events[i] = sponsorEventResponse{SponsorEvent: e, Photos: photos}
	}

	if sponsor.CompanyId != nil {
		var jobs []models.JobListing
		if err := h.db.Where("company_id = ? AND end_date >= ?", *sponsor.CompanyId, time.Now()).
			Order("created_at DESC").Find(&jobs).Error; err != nil {
			log.Printf("Failed to list jobs for sponsor %s: %v", sponsor.Id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sponsor activity"})
			return
		}
		for _, j := range jobs {
			resp.Jobs = append(resp.Jobs, sponsorJobResponse{
				Id:        j.Id,
				Title:     j.Name,
				JobType:   j.JobType,
				Location:  j.Location,
				EndDate:   j.EndDate,
				CreatedAt: j.CreatedAt,
			})
		}
	}

	c.JSON(http.StatusOK, resp)
}

// sortSponsorEvents puts upcoming events first, soonest first, then past
// events, most recent first.
func sortSponsorEvents(events []models.SponsorEvent, now time.Time) {
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i].StartAt, events[j].StartAt
		aUpcoming, bUpcoming := !a.Before(now), !b.Before(now)
		if aUpcoming != bUpcoming {
			return aUpcoming
		}
		if aUpcoming {
			return a.Before(b)
		}
		return a.After(b)
	})
}

type linkSponsorEventRequest struct {
	LumaEventId string    `json:"lumaEventId"`
	Name        string    `json:"name"`
	StartAt     time.Time `json:"startAt"`
	CoverUrl    string    `json:"coverUrl"`
	Url         string    `json:"url"`
	Description string    `json:"description"`
}

// LinkEvent links an event from a JSON linkSponsorEventRequest: its details
// as the admin's browser got them from Luma (startAt in RFC 3339). Linking
// the same event twice is a 409.
func (h *SponsorHandler) LinkEvent(c *gin.Context) {
	var req linkSponsorEventRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Body must be JSON with lumaEventId, name and startAt"})
		return
	}
	req.LumaEventId = strings.TrimSpace(req.LumaEventId)
	req.Name = strings.TrimSpace(req.Name)
	req.CoverUrl = strings.TrimSpace(req.CoverUrl)
	req.Url = strings.TrimSpace(req.Url)
	req.Description = strings.TrimSpace(req.Description)
	if msg := validateSponsorEvent(req); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}

	var existing int64
	if err := h.db.Model(&models.SponsorEvent{}).
		Where("sponsor_id = ? AND luma_event_id = ?", sponsor.Id, req.LumaEventId).
		Count(&existing).Error; err != nil {
		log.Printf("Failed to check events for sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to link event"})
		return
	}
	if existing > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "This event is already linked to " + sponsor.Name})
		return
	}

	event := models.SponsorEvent{
		Id:          uuid.New(),
		SponsorId:   sponsor.Id,
		LumaEventId: req.LumaEventId,
		Name:        req.Name,
		StartAt:     req.StartAt,
		CoverUrl:    req.CoverUrl,
		Url:         req.Url,
		Description: req.Description,
	}
	if err := h.db.Create(&event).Error; err != nil {
		log.Printf("Failed to link event %s to sponsor %s: %v", req.LumaEventId, sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to link event"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"message": "Event linked",
		"event":   sponsorEventResponse{SponsorEvent: event, Photos: []sponsorEventPhotoResponse{}},
	})
}

func validateSponsorEvent(req linkSponsorEventRequest) string {
	if req.LumaEventId == "" {
		return "Luma event ID is required"
	}
	if utf8.RuneCountInString(req.LumaEventId) > maxLumaEventIdLength {
		return "Luma event ID is too long"
	}
	if req.Name == "" {
		return "Event name is required"
	}
	if utf8.RuneCountInString(req.Name) > maxSponsorEventNameLength {
		return "Event name must be at most 200 characters"
	}
	if req.StartAt.IsZero() {
		return "Event start time is required"
	}
	if req.CoverUrl != "" && !isHTTPURL(req.CoverUrl) {
		return "Cover image URL must start with http:// or https://"
	}
	if req.Url != "" && !isHTTPURL(req.Url) {
		return "Event URL must start with http:// or https://"
	}
	return validateSponsorEventDescription(req.Description)
}

func validateSponsorEventDescription(description string) string {
	if utf8.RuneCountInString(description) > maxSponsorEventDescriptionLength {
		return "Event description must be at most 1000 characters"
	}
	return ""
}

type updateSponsorEventRequest struct {
	Description string `json:"description"`
}

// UpdateEvent changes a linked event's description. The other details are
// Luma's; to refresh them, link the event again.
func (h *SponsorHandler) UpdateEvent(c *gin.Context) {
	var req updateSponsorEventRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Body must be JSON with a description"})
		return
	}
	description := strings.TrimSpace(req.Description)
	if msg := validateSponsorEventDescription(description); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}

	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	event, ok := h.findSponsorEvent(c, sponsor)
	if !ok {
		return
	}
	if err := h.db.Model(&models.SponsorEvent{}).Where("id = ?", event.Id).
		Update("description", description).Error; err != nil {
		log.Printf("Failed to update event %s: %v", event.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save event"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Event saved"})
}

// UnlinkEvent removes an event from a sponsor, with its photos.
func (h *SponsorHandler) UnlinkEvent(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	event, ok := h.findSponsorEvent(c, sponsor)
	if !ok {
		return
	}
	if err := h.deleteSponsorEvents([]models.SponsorEvent{event}); err != nil {
		log.Printf("Failed to unlink event %s from sponsor %s: %v", event.Id, sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to unlink event"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Event unlinked"})
}

// AddEventPhoto adds a "photo" file (PNG, JPEG or WebP, at most
// maxSponsorEventPhotoBytes) to a linked event, up to maxSponsorEventPhotos.
func (h *SponsorHandler) AddEventPhoto(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSponsorEventPhotoUploadBytes)
	if err := c.Request.ParseMultipartForm(maxSponsorEventPhotoUploadBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Photo must be at most 5 MB"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Request must be a multipart form"})
		return
	}

	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	event, ok := h.findSponsorEvent(c, sponsor)
	if !ok {
		return
	}

	file, err := c.FormFile("photo")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Photo file is required"})
		return
	}
	data, err := readLimitedUpload(file, maxSponsorEventPhotoBytes, errSponsorEventPhotoTooLarge)
	if errors.Is(err, errSponsorEventPhotoTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Photo must be at most 5 MB"})
		return
	}
	if err != nil {
		log.Printf("Failed to read event photo: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Could not read photo file"})
		return
	}
	ext, ok := detectSponsorLogoType(data)
	if _, isPhoto := sponsorEventPhotoTypes[ext]; !ok || !isPhoto {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Photo must be a PNG, JPEG or WebP image"})
		return
	}

	var count int64
	if err := h.db.Model(&models.SponsorEventPhoto{}).
		Where("sponsor_event_id = ?", event.Id).Count(&count).Error; err != nil {
		log.Printf("Failed to count photos for event %s: %v", event.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save photo"})
		return
	}
	if count >= maxSponsorEventPhotos {
		c.JSON(http.StatusConflict, gin.H{"error": "An event can have at most 10 photos. Remove one first."})
		return
	}

	store, err := h.openBlobStore()
	if err != nil {
		log.Printf("Failed to init blob store: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store photo"})
		return
	}
	photoID := uuid.New()
	blob, err := models.NewBlobData("sponsor-event-photo", ext, photoID, data, h.db, store)
	if err != nil {
		log.Printf("Failed to store event photo: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store photo"})
		return
	}

	photo := models.SponsorEventPhoto{
		Id:             photoID,
		SponsorEventId: event.Id,
		Blob:           blob.BlobId,
		SortOrder:      int(count),
	}
	if err := h.db.Create(&photo).Error; err != nil {
		log.Printf("Failed to save event photo: %v", err)
		if err := blob.DeleteData(&blob.BlobId, h.db, store); err != nil {
			log.Printf("Failed to clean up unsaved event photo: %v", err)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save photo"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"message": "Photo added", "photo": sponsorEventPhotoResponse{Id: photo.Id}})
}

// DeleteEventPhoto removes one photo from a linked event.
func (h *SponsorHandler) DeleteEventPhoto(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	event, ok := h.findSponsorEvent(c, sponsor)
	if !ok {
		return
	}
	photo, ok := h.findSponsorEventPhoto(c, event)
	if !ok {
		return
	}
	if err := h.db.Unscoped().Where("id = ?", photo.Id).Delete(&models.SponsorEventPhoto{}).Error; err != nil {
		log.Printf("Failed to delete event photo %s: %v", photo.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to remove photo"})
		return
	}
	h.deleteBlob(photo.Blob)
	c.JSON(http.StatusOK, gin.H{"message": "Photo removed"})
}

// GetEventPhoto serves an event photo.
func (h *SponsorHandler) GetEventPhoto(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	event, ok := h.findSponsorEvent(c, sponsor)
	if !ok {
		return
	}
	photo, ok := h.findSponsorEventPhoto(c, event)
	if !ok {
		return
	}

	var blob models.BlobData
	if err := h.db.Where("blob_id = ?", photo.Blob).First(&blob).Error; err != nil {
		log.Printf("Failed to find blob for event photo %s: %v", photo.Id, err)
		c.JSON(http.StatusNotFound, gin.H{"error": "Photo not found"})
		return
	}
	store, err := h.openBlobStore()
	if err != nil {
		log.Printf("Failed to init blob store: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load photo"})
		return
	}
	data, err := blob.GetData(store)
	if err != nil {
		log.Printf("Failed to fetch event photo %s: %v", photo.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load photo"})
		return
	}
	contentType, known := sponsorEventPhotoTypes[blob.FType]
	if !known {
		contentType = "application/octet-stream"
	}
	c.Header("X-Content-Type-Options", "nosniff")
	// A photo ID's content never changes.
	c.Header("Cache-Control", "public, max-age=86400")
	c.Data(http.StatusOK, contentType, data)
}

// findSponsorEvent loads sponsor's event named by :eventId, writing the
// error response itself when it can't.
func (h *SponsorHandler) findSponsorEvent(c *gin.Context, sponsor models.Sponsor) (models.SponsorEvent, bool) {
	var event models.SponsorEvent
	id, err := uuid.Parse(c.Param("eventId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid event ID"})
		return event, false
	}
	if err := h.db.Where("id = ? AND sponsor_id = ?", id, sponsor.Id).First(&event).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Event not found"})
		} else {
			log.Printf("Failed to load event %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load event"})
		}
		return event, false
	}
	return event, true
}

// findSponsorEventPhoto loads event's photo named by :photoId, writing the
// error response itself when it can't.
func (h *SponsorHandler) findSponsorEventPhoto(c *gin.Context, event models.SponsorEvent) (models.SponsorEventPhoto, bool) {
	var photo models.SponsorEventPhoto
	id, err := uuid.Parse(c.Param("photoId"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid photo ID"})
		return photo, false
	}
	if err := h.db.Where("id = ? AND sponsor_event_id = ?", id, event.Id).First(&photo).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Photo not found"})
		} else {
			log.Printf("Failed to load photo %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load photo"})
		}
		return photo, false
	}
	return photo, true
}

// deleteSponsorEvents removes events and their photo rows, then (best
// effort) the stored photos.
func (h *SponsorHandler) deleteSponsorEvents(events []models.SponsorEvent) error {
	if len(events) == 0 {
		return nil
	}
	eventIDs := make([]uuid.UUID, len(events))
	for i, e := range events {
		eventIDs[i] = e.Id
	}
	var photos []models.SponsorEventPhoto
	err := h.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sponsor_event_id IN ?", eventIDs).Find(&photos).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Where("sponsor_event_id IN ?", eventIDs).Delete(&models.SponsorEventPhoto{}).Error; err != nil {
			return err
		}
		return tx.Unscoped().Where("id IN ?", eventIDs).Delete(&models.SponsorEvent{}).Error
	})
	if err != nil {
		return err
	}
	for _, p := range photos {
		h.deleteBlob(p.Blob)
	}
	return nil
}

// summariseActivity sets each sponsor's activity counts, in two queries for
// the whole list.
func (h *SponsorHandler) summariseActivity(sponsors []models.Sponsor, now time.Time) error {
	if len(sponsors) == 0 {
		return nil
	}

	var eventRows []struct {
		SponsorId uuid.UUID
		Total     int
		Upcoming  int
	}
	if err := h.db.Model(&models.SponsorEvent{}).
		Select("sponsor_id, COUNT(*) AS total, COUNT(*) FILTER (WHERE start_at >= ?) AS upcoming", now).
		Group("sponsor_id").Scan(&eventRows).Error; err != nil {
		return err
	}
	events := make(map[uuid.UUID]int, len(eventRows))
	upcoming := make(map[uuid.UUID]int, len(eventRows))
	for _, r := range eventRows {
		events[r.SponsorId] = r.Total
		upcoming[r.SponsorId] = r.Upcoming
	}

	var companyIDs []uuid.UUID
	for _, s := range sponsors {
		if s.CompanyId != nil {
			companyIDs = append(companyIDs, *s.CompanyId)
		}
	}
	openJobs := map[uuid.UUID]int{}
	if len(companyIDs) > 0 {
		var jobRows []struct {
			CompanyId uuid.UUID
			Open      int
		}
		if err := h.db.Model(&models.JobListing{}).
			Select("company_id, COUNT(*) AS open").
			Where("company_id IN ? AND end_date >= ?", companyIDs, now).
			Group("company_id").Scan(&jobRows).Error; err != nil {
			return err
		}
		for _, r := range jobRows {
			openJobs[r.CompanyId] = r.Open
		}
	}

	for i := range sponsors {
		s := &sponsors[i]
		s.EventCount = events[s.Id]
		s.NewActivityCount = upcoming[s.Id]
		if s.CompanyId != nil {
			s.OpenJobCount = openJobs[*s.CompanyId]
			s.NewActivityCount += openJobs[*s.CompanyId]
		}
		s.NewActivity = s.NewActivityCount > 0
	}
	return nil
}
