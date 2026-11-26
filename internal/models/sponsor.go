package models

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SponsorTier is a sponsor's partnership level. It decides the sponsor's
// section and card size on the public page.
type SponsorTier string

const (
	SponsorTierMainPartner SponsorTier = "main_partner"
	SponsorTierPartner     SponsorTier = "partner"
	SponsorTierSponsor     SponsorTier = "sponsor"
	SponsorTierSupporter   SponsorTier = "supporter"
)

// SponsorTierLimits caps how many sponsors a tier may hold. Unlisted tiers
// are unlimited.
var SponsorTierLimits = map[SponsorTier]int{
	SponsorTierMainPartner: 1,
	SponsorTierPartner:     3,
}

// Valid reports whether t is one of the four tiers.
func (t SponsorTier) Valid() bool {
	switch t {
	case SponsorTierMainPartner, SponsorTierPartner, SponsorTierSponsor, SponsorTierSupporter:
		return true
	}
	return false
}

// Sponsor is a company shown on the public sponsors page, managed through
// /admin/sponsors.
type Sponsor struct {
	gorm.Model
	Id         uuid.UUID `gorm:"uniqueIndex" json:"id"`
	Name       string    `gorm:"not null" json:"name"`
	WebsiteUrl string    `json:"websiteUrl"`
	// Description is shown on the page where the layout has room for it.
	Description string `gorm:"type:text;not null;default:''" json:"description"`
	// Defaults to sponsor, an unlimited tier, for rows from before tiers.
	Tier SponsorTier `gorm:"type:text;not null;default:'sponsor'" json:"tier"`
	// ShowInColour keeps a supporter's logo in its own colours instead of
	// one colour.
	ShowInColour bool      `gorm:"not null;default:false" json:"showInColour"`
	Logo         uuid.UUID `json:"logo"` // reference to a blob_data object
	// CompanyId is the company whose open jobs show on the sponsor's card,
	// or nil.
	CompanyId *uuid.UUID `json:"companyId"`

	// Worked out when listing sponsors, not stored.
	// NewActivity: an upcoming linked event or an open job.
	NewActivity bool `gorm:"-" json:"newActivity"`
	// NewActivityCount: upcoming linked events plus open jobs.
	NewActivityCount int `gorm:"-" json:"newActivityCount"`
	EventCount       int `gorm:"-" json:"eventCount"`
	OpenJobCount     int `gorm:"-" json:"openJobCount"`

	// SortOrder: lower comes first, ties in the order sponsors were added.
	SortOrder int `gorm:"not null;default:0" json:"sortOrder"`
}
