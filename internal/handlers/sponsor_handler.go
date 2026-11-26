package handlers

import (
	"backend/internal/config"
	"backend/internal/middleware"
	"backend/internal/models"
	"backend/internal/utils"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	maxSponsorLogoBytes = 2 << 20 // 2 MiB
	// maxSponsorUploadBytes caps the whole Create request: the logo plus
	// room for the other fields.
	maxSponsorUploadBytes       = maxSponsorLogoBytes + 1<<20
	maxSponsorNameLength        = 100
	maxSponsorDescriptionLength = 600
)

var errSponsorLogoTooLarge = errors.New("logo exceeds the size limit")

// sponsorLogoTypes maps the extension stored in BlobData.FType to the
// Content-Type the logo is served with.
var sponsorLogoTypes = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"webp": "image/webp",
	"svg":  "image/svg+xml",
}

type SponsorHandler struct {
	db  *gorm.DB
	cfg *config.Config
	// openBlobStore is swapped for an in-memory store in tests.
	openBlobStore func() (utils.BlobStore, error)
}

func NewSponsorHandler(db *gorm.DB, cfg *config.Config) *SponsorHandler {
	return &SponsorHandler{
		db:  db,
		cfg: cfg,
		openBlobStore: func() (utils.BlobStore, error) {
			store, err := utils.InitS3SDK(cfg)
			return store, err
		},
	}
}

func (h *SponsorHandler) Register(r *gin.RouterGroup) {
	sponsors := r.Group("/sponsors")
	sponsors.GET("", h.List)
	sponsors.GET("/:id/logo", h.GetLogo)

	admin := r.Group("/admin/sponsors")
	admin.Use(middleware.AuthRequiredJWT(h.cfg))
	admin.Use(middleware.RoleRequired(h.cfg, "admin"))
	admin.POST("", h.Create)
	admin.PUT("/order", h.Reorder)
	admin.PATCH("/:id", h.Update)
	admin.DELETE("/:id", h.Delete)

	h.registerActivityRoutes(sponsors, admin)
}

// List returns every sponsor in display order, with the activity counts
// set. Always an array, never null.
func (h *SponsorHandler) List(c *gin.Context) {
	sponsors := []models.Sponsor{}
	if err := h.db.Order("sort_order ASC, created_at ASC").Find(&sponsors).Error; err != nil {
		log.Printf("Failed to list sponsors: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list sponsors"})
		return
	}
	if err := h.summariseActivity(sponsors, time.Now()); err != nil {
		// The counts are nice-to-haves: list the sponsors anyway.
		log.Printf("Failed to summarise sponsor activity: %v", err)
	}
	c.JSON(http.StatusOK, sponsors)
}

// Create adds a sponsor from a multipart form:
//   - name (required), websiteUrl (http/https), description
//   - tier (defaults to sponsor; 409 when the tier is full)
//   - showInColour ("true" keeps the logo's own colours)
//   - sortOrder (integer, defaults to the end of the list)
//   - logo (required PNG, JPEG, WebP or SVG, at most maxSponsorLogoBytes)
func (h *SponsorHandler) Create(c *gin.Context) {
	// Refuse oversized uploads as they arrive. Parsing before any PostForm
	// call turns them into a 413 rather than "name is required".
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSponsorUploadBytes)
	if err := c.Request.ParseMultipartForm(maxSponsorUploadBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Logo must be at most 2 MB"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Request must be a multipart form"})
		return
	}

	name := strings.TrimSpace(c.PostForm("name"))
	websiteUrl := strings.TrimSpace(c.PostForm("websiteUrl"))
	description := strings.TrimSpace(c.PostForm("description"))
	if msg := validateSponsorFields(name, websiteUrl, description); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	tier := models.SponsorTierSponsor
	if raw := strings.TrimSpace(c.PostForm("tier")); raw != "" {
		tier = models.SponsorTier(raw)
		if !tier.Valid() {
			c.JSON(http.StatusBadRequest, gin.H{"error": invalidSponsorTierMessage})
			return
		}
	}
	showInColour := strings.EqualFold(strings.TrimSpace(c.PostForm("showInColour")), "true")

	var requestedOrder *int
	if raw := strings.TrimSpace(c.PostForm("sortOrder")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Sort order must be a whole number"})
			return
		}
		requestedOrder = &n
	}

	file, err := c.FormFile("logo")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Logo file is required"})
		return
	}
	data, err := readSponsorLogo(file)
	if errors.Is(err, errSponsorLogoTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Logo must be at most 2 MB"})
		return
	}
	if err != nil {
		log.Printf("Failed to read sponsor logo: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Could not read logo file"})
		return
	}
	ext, ok := detectSponsorLogoType(data)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Logo must be a PNG, JPEG, WebP or SVG image"})
		return
	}

	// Checked before the logo is stored, so a refused sponsor leaves nothing behind.
	if msg, err := h.tierFullMessage(tier, nil); err != nil {
		log.Printf("Failed to count sponsors in tier %s: %v", tier, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return
	} else if msg != "" {
		c.JSON(http.StatusConflict, gin.H{"error": msg})
		return
	}

	// Without an explicit order, a new sponsor goes after everyone else.
	var sortOrder int
	if requestedOrder != nil {
		sortOrder = *requestedOrder
	} else if err := h.db.Model(&models.Sponsor{}).
		Select("COALESCE(MAX(sort_order) + 1, 0)").Scan(&sortOrder).Error; err != nil {
		log.Printf("Failed to find next sponsor position: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return
	}

	store, err := h.openBlobStore()
	if err != nil {
		log.Printf("Failed to init blob store: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store logo"})
		return
	}

	sponsorID := uuid.New()
	logoBlob, err := models.NewBlobData("sponsor-logo", ext, sponsorID, data, h.db, store)
	if err != nil {
		log.Printf("Failed to store sponsor logo: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to store logo"})
		return
	}

	sponsor := models.Sponsor{
		Id:           sponsorID,
		Name:         name,
		WebsiteUrl:   websiteUrl,
		Description:  description,
		Tier:         tier,
		ShowInColour: showInColour,
		Logo:         logoBlob.BlobId,
		SortOrder:    sortOrder,
	}
	if err := h.db.Create(&sponsor).Error; err != nil {
		log.Printf("Failed to create sponsor: %v", err)
		// Don't leave an orphaned logo behind when the sponsor itself failed.
		if err := logoBlob.DeleteData(&logoBlob.BlobId, h.db, store); err != nil {
			log.Printf("Failed to clean up logo for unsaved sponsor: %v", err)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"message": "Sponsor added", "sponsor": sponsor})
}

type updateSponsorRequest struct {
	Name         string `json:"name"`
	WebsiteUrl   string `json:"websiteUrl"`
	Description  string `json:"description"`
	Tier         string `json:"tier"`
	ShowInColour bool   `json:"showInColour"`
	// Left out keeps the current link; "" removes it.
	CompanyId *string `json:"companyId"`
}

// Update replaces a sponsor's details from a JSON updateSponsorRequest, with
// the same rules as Create. An empty tier keeps the current one. The logo
// and position don't change here (re-add the sponsor, or use Reorder).
func (h *SponsorHandler) Update(c *gin.Context) {
	var req updateSponsorRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Body must be JSON with name, websiteUrl and description"})
		return
	}
	name := strings.TrimSpace(req.Name)
	websiteUrl := strings.TrimSpace(req.WebsiteUrl)
	description := strings.TrimSpace(req.Description)
	if msg := validateSponsorFields(name, websiteUrl, description); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	requestedTier := models.SponsorTier(strings.TrimSpace(req.Tier))
	if requestedTier != "" && !requestedTier.Valid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": invalidSponsorTierMessage})
		return
	}

	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}

	companyID := sponsor.CompanyId
	if req.CompanyId != nil {
		companyID, ok = h.parseSponsorCompany(c, *req.CompanyId)
		if !ok {
			return
		}
	}

	tier := sponsor.Tier
	if requestedTier != "" {
		tier = requestedTier
	}
	if msg, err := h.tierFullMessage(tier, &sponsor.Id); err != nil {
		log.Printf("Failed to count sponsors in tier %s: %v", tier, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return
	} else if msg != "" {
		c.JSON(http.StatusConflict, gin.H{"error": msg})
		return
	}

	// Filter on the uuid column: gorm.Model's numeric ID isn't the key.
	if err := h.db.Model(&models.Sponsor{}).Where("id = ?", sponsor.Id).Updates(map[string]any{
		"name":           name,
		"website_url":    websiteUrl,
		"description":    description,
		"tier":           tier,
		"show_in_colour": req.ShowInColour,
		"company_id":     companyID,
	}).Error; err != nil {
		log.Printf("Failed to update sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return
	}

	sponsor.Name = name
	sponsor.WebsiteUrl = websiteUrl
	sponsor.Description = description
	sponsor.Tier = tier
	sponsor.ShowInColour = req.ShowInColour
	sponsor.CompanyId = companyID
	c.JSON(http.StatusOK, gin.H{"message": "Sponsor updated", "sponsor": sponsor})
}

type reorderSponsorsRequest struct {
	IDs []uuid.UUID `json:"ids"`
}

var errSponsorListChanged = errors.New("sponsor list changed")

// Reorder sets every sponsor's position from {"ids": [...]}, all sponsors
// in their new order. A list that doesn't name each current sponsor exactly
// once (someone added or removed one meanwhile) gets a 409.
func (h *SponsorHandler) Reorder(c *gin.Context) {
	var req reorderSponsorsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Body must be {\"ids\": [sponsor IDs in order]}"})
		return
	}
	seen := make(map[uuid.UUID]bool, len(req.IDs))
	for _, id := range req.IDs {
		if seen[id] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Each sponsor may appear only once"})
			return
		}
		seen[id] = true
	}

	err := h.db.Transaction(func(tx *gorm.DB) error {
		var current []uuid.UUID
		if err := tx.Model(&models.Sponsor{}).Pluck("id", &current).Error; err != nil {
			return err
		}
		if len(current) != len(req.IDs) {
			return errSponsorListChanged
		}
		for _, id := range current {
			if !seen[id] {
				return errSponsorListChanged
			}
		}
		for position, id := range req.IDs {
			if err := tx.Model(&models.Sponsor{}).Where("id = ?", id).
				Update("sort_order", position).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errSponsorListChanged) {
		c.JSON(http.StatusConflict, gin.H{"error": "The sponsor list has changed since you loaded it. Reload and try again."})
		return
	}
	if err != nil {
		log.Printf("Failed to reorder sponsors: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor order"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Sponsor order saved"})
}

// Delete removes a sponsor, then (best effort) its logo, events and photos.
// The row goes first so the page stops showing it even if cleanup fails.
func (h *SponsorHandler) Delete(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}

	if err := h.db.Unscoped().Where("id = ?", sponsor.Id).Delete(&models.Sponsor{}).Error; err != nil {
		log.Printf("Failed to delete sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to remove sponsor"})
		return
	}

	if sponsor.Logo != uuid.Nil {
		h.deleteBlob(sponsor.Logo)
	}

	var events []models.SponsorEvent
	if err := h.db.Where("sponsor_id = ?", sponsor.Id).Find(&events).Error; err != nil {
		log.Printf("Failed to find events of removed sponsor %s: %v", sponsor.Id, err)
	} else if err := h.deleteSponsorEvents(events); err != nil {
		log.Printf("Failed to remove events of removed sponsor %s: %v", sponsor.Id, err)
	}

	c.JSON(http.StatusOK, gin.H{"message": "Sponsor removed"})
}

// GetLogo serves a sponsor's logo with the Content-Type it was uploaded as.
func (h *SponsorHandler) GetLogo(c *gin.Context) {
	sponsor, ok := h.findSponsor(c)
	if !ok {
		return
	}
	if sponsor.Logo == uuid.Nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Sponsor has no logo"})
		return
	}

	var logoBlob models.BlobData
	if err := h.db.Where("blob_id = ?", sponsor.Logo).First(&logoBlob).Error; err != nil {
		log.Printf("Failed to find logo blob for sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusNotFound, gin.H{"error": "Logo not found"})
		return
	}
	store, err := h.openBlobStore()
	if err != nil {
		log.Printf("Failed to init blob store: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load logo"})
		return
	}
	data, err := logoBlob.GetData(store)
	if err != nil {
		log.Printf("Failed to fetch logo for sponsor %s: %v", sponsor.Id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load logo"})
		return
	}

	contentType, known := sponsorLogoTypes[logoBlob.FType]
	if !known {
		contentType = "application/octet-stream"
	}
	// An SVG opened directly (not through <img>) runs as a document on this
	// origin; the sandbox CSP keeps any script inside it from executing.
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	c.Header("X-Content-Type-Options", "nosniff")
	// A sponsor's logo never changes. If replacing one is ever added, put the
	// blob ID in the URL, or browsers may show the old logo for an hour.
	c.Header("Cache-Control", "public, max-age=3600")
	c.Data(http.StatusOK, contentType, data)
}

// findSponsor loads the sponsor named by :id, writing the error response
// itself when it can't.
func (h *SponsorHandler) findSponsor(c *gin.Context) (models.Sponsor, bool) {
	var sponsor models.Sponsor
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid sponsor ID"})
		return sponsor, false
	}
	if err := h.db.Where("id = ?", id).First(&sponsor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Sponsor not found"})
		} else {
			log.Printf("Failed to load sponsor %s: %v", id, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load sponsor"})
		}
		return sponsor, false
	}
	return sponsor, true
}

// parseSponsorCompany turns an edit's companyId into the value to store:
// nil for "", else the ID of an existing company. It writes the error
// response itself when the ID is bad.
func (h *SponsorHandler) parseSponsorCompany(c *gin.Context, raw string) (*uuid.UUID, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid company ID"})
		return nil, false
	}
	var count int64
	if err := h.db.Model(&models.Company{}).Where("id = ?", id).Count(&count).Error; err != nil {
		log.Printf("Failed to look up company %s: %v", id, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save sponsor"})
		return nil, false
	}
	if count == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "That company doesn't exist"})
		return nil, false
	}
	return &id, true
}

// deleteBlob removes a stored logo or photo, best effort: failures are
// logged and the object is left in storage.
func (h *SponsorHandler) deleteBlob(blobID uuid.UUID) {
	var blob models.BlobData
	if err := h.db.Where("blob_id = ?", blobID).First(&blob).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("Sponsor file %s already gone", blobID)
		} else {
			log.Printf("Failed to look up sponsor file %s, left in storage: %v", blobID, err)
		}
		return
	}
	store, err := h.openBlobStore()
	if err != nil {
		log.Printf("Failed to init blob store, file %s left in storage: %v", blobID, err)
		return
	}
	if err := blob.DeleteData(&blobID, h.db, store); err != nil {
		log.Printf("Failed to delete sponsor file %s: %v", blobID, err)
	}
}

func readSponsorLogo(file *multipart.FileHeader) ([]byte, error) {
	return readLimitedUpload(file, maxSponsorLogoBytes, errSponsorLogoTooLarge)
}

// readLimitedUpload reads the whole upload, returning tooLarge past limit
// bytes even if the client under-reported its size.
func readLimitedUpload(file *multipart.FileHeader, limit int64, tooLarge error) ([]byte, error) {
	if file.Size > limit {
		return nil, tooLarge
	}
	f, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

// detectSponsorLogoType identifies the logo from its bytes rather than its
// filename, returning the extension to store it under.
func detectSponsorLogoType(data []byte) (string, bool) {
	sniffed := http.DetectContentType(data)
	switch sniffed {
	case "image/png":
		return "png", true
	case "image/jpeg":
		return "jpg", true
	case "image/webp":
		return "webp", true
	}
	// Go's sniffer has no SVG signature and reports it as XML or plain text.
	// Anything it calls HTML is refused even if it contains an <svg> tag.
	isXMLOrText := strings.HasPrefix(sniffed, "text/xml") || strings.HasPrefix(sniffed, "text/plain")
	if isXMLOrText && looksLikeSVG(data) {
		return "svg", true
	}
	return "", false
}

func looksLikeSVG(data []byte) bool {
	head := data
	if len(head) > 1024 {
		head = head[:1024]
	}
	return bytes.Contains(bytes.ToLower(head), []byte("<svg"))
}

const invalidSponsorTierMessage = "Tier must be main_partner, partner, sponsor or supporter"

// sponsorTierNames are how tiers are named in error messages.
var sponsorTierNames = map[models.SponsorTier]string{
	models.SponsorTierMainPartner: "main partner",
	models.SponsorTierPartner:     "partner",
}

// tierFullMessage returns the error to show when tier is at its limit, not
// counting except (the sponsor being edited), or "" when there's room. Two
// admins saving at once could both pass; accepted for an admin-only form.
func (h *SponsorHandler) tierFullMessage(tier models.SponsorTier, except *uuid.UUID) (string, error) {
	limit, limited := models.SponsorTierLimits[tier]
	if !limited {
		return "", nil
	}
	query := h.db.Model(&models.Sponsor{}).Where("tier = ?", tier)
	if except != nil {
		query = query.Where("id <> ?", *except)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return "", err
	}
	if count < int64(limit) {
		return "", nil
	}
	name := sponsorTierNames[tier]
	if limit == 1 {
		return fmt.Sprintf("There can only be one %s. Move the current one to another tier first.", name), nil
	}
	return fmt.Sprintf("There can be at most %d %ss. Move one of them to another tier first.", limit, name), nil
}

// validateSponsorFields checks the trimmed text fields of Create and
// Update, returning the message to show, or "" when they're fine.
func validateSponsorFields(name, websiteUrl, description string) string {
	if name == "" {
		return "Sponsor name is required"
	}
	if utf8.RuneCountInString(name) > maxSponsorNameLength {
		return "Sponsor name must be at most 100 characters"
	}
	if websiteUrl != "" && !isHTTPURL(websiteUrl) {
		return "Website URL must start with http:// or https://"
	}
	if utf8.RuneCountInString(description) > maxSponsorDescriptionLength {
		return "Description must be at most 600 characters"
	}
	return ""
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
