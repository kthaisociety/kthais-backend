package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SponsorEvent is a Luma event a sponsor took part in, shown on its card.
//
// The details are copied from Luma when linked rather than looked up live:
// the site's Luma listing only covers the first page of events, and a copy
// lets the card load in one request. To pick up changes, link it again.
type SponsorEvent struct {
	gorm.Model
	Id        uuid.UUID `gorm:"uniqueIndex" json:"id"`
	SponsorId uuid.UUID `gorm:"not null;uniqueIndex:idx_sponsor_events_sponsor_luma" json:"sponsorId"`
	// LumaEventId is Luma's api_id (evt-...), as /events/[id] takes it, or
	// "manual-..." for events entered by hand. Unique per sponsor.
	LumaEventId string    `gorm:"not null;uniqueIndex:idx_sponsor_events_sponsor_luma" json:"lumaEventId"`
	Name        string    `gorm:"not null" json:"name"`
	StartAt     time.Time `gorm:"not null" json:"startAt"`
	// CoverUrl is Luma's cover image, shown before any uploaded photos.
	CoverUrl string `gorm:"not null;default:''" json:"coverUrl"`
	// Url is the event's page on Luma.
	Url string `gorm:"not null;default:''" json:"url"`
	// Description starts as Luma's, if any, and admins can edit it.
	Description string `gorm:"type:text;not null;default:''" json:"description"`
}

// SponsorEventPhoto is an admin-uploaded photo of a linked event.
type SponsorEventPhoto struct {
	gorm.Model
	Id             uuid.UUID `gorm:"uniqueIndex" json:"id"`
	SponsorEventId uuid.UUID `gorm:"not null;index" json:"sponsorEventId"`
	Blob           uuid.UUID `gorm:"not null" json:"-"` // reference to a blob_data object
	// SortOrder is the upload order.
	SortOrder int `gorm:"not null;default:0" json:"sortOrder"`
}
