package iepnb

import "fmt"

// ValidationError represents invalid caller input, flags, coordinates, CQL filters, or environment configuration (exit 2).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// NotFoundError represents a verified empty lookup for a specific site code (exit 3).
type NotFoundError struct {
	Message string
}

func (e *NotFoundError) Error() string { return e.Message }

// UpstreamError represents an HTTP, network, WFS ExceptionReport, rate-limit, or malformed payload failure (exit 1).
type UpstreamError struct {
	StatusCode int
	Blocked    bool
	RetryAfter string
	Message    string
}

func (e *UpstreamError) Error() string {
	if e.RetryAfter != "" {
		return fmt.Sprintf("%s (Retry-After: %s)", e.Message, e.RetryAfter)
	}
	return e.Message
}

// SourceInfo identifies the official MITECO / IEPNB GeoServer WFS data source and open-data license.
type SourceInfo struct {
	Name              string `json:"name"`
	Service           string `json:"service"`
	URL               string `json:"url"`
	License           string `json:"license"`
	LicenseURL        string `json:"license_url,omitempty"`
	ReuseNoticeURL    string `json:"reuse_notice_url,omitempty"`
	Note              string `json:"note,omitempty"`
	LocalTestOverride bool   `json:"local_test_override,omitempty"`
}

// LayerInfo describes one supported MITECO IEPNB GeoServer WFS 2.0.0 layer.
type LayerInfo struct {
	Key            string   `json:"key"`
	Dataset        string   `json:"dataset"`
	Workspace      string   `json:"workspace"`
	EndpointPath   string   `json:"endpoint_path"`
	WFSLayer       string   `json:"wfs_layer"`
	GeometryType   string   `json:"geometry_type"`
	ReferenceCount int      `json:"reference_count"`
	Description    string   `json:"description"`
	PropertyNames  []string `json:"-"`
}

// CheckPointOptions configures a concurrent RN2000 + ENP WFS bounding-box screening check around (Lat, Lon).
type CheckPointOptions struct {
	Lat        float64
	Lon        float64
	ToleranceM int
	Limit      int
}

// SearchRN2000Options configures a read-only WFS attribute search on RN2000:rn2000_2024.
type SearchRN2000Options struct {
	Query string
	Type  string // Optional: A (ZEPA), B (LIC/ZEC), C (LIC/ZEC + ZEPA) or aliases
	Scope string // Optional: terrestre, marino, mixto (or English aliases)
	Limit int
}

// SearchENPOptions configures a read-only WFS attribute search on ENP:enp_2024.
type SearchENPOptions struct {
	Query       string
	Designation string // Optional partial match on figura (e.g. "Parque Nacional")
	Scope       string // Optional: terrestre, marino, mixto (or English aliases)
	Limit       int
}

// SiteLookupOptions configures an exact site code lookup across RN2000 and/or ENP.
type SiteLookupOptions struct {
	Code    string
	Dataset string // "all" (default), "rn2000", or "enp"
}

// SiteRecord represents one normalized Red Natura 2000 or Espacios Naturales Protegidos feature.
// Optional numeric and boolean fields are pointers so missing or unparseable upstream values are never coerced to 0 or false.
type SiteRecord struct {
	Dataset            string   `json:"dataset"`
	WFSLayer           string   `json:"wfs_layer"`
	FeatureID          string   `json:"feature_id,omitempty"`
	RecordID           *int     `json:"record_id,omitempty"`
	SiteCode           string   `json:"site_code,omitempty"`
	IDRef              string   `json:"id_ref,omitempty"`
	IDRefES            string   `json:"id_ref_es,omitempty"`
	SiteUID            string   `json:"site_uid,omitempty"`
	InspireCode        string   `json:"inspire_code,omitempty"`
	Name               string   `json:"name,omitempty"`
	DesignationCode    string   `json:"designation_code,omitempty"`
	Designation        string   `json:"designation,omitempty"`
	ProtectionCategory string   `json:"protection_category,omitempty"`
	Group              string   `json:"group,omitempty"`
	GroupID            *int     `json:"group_id,omitempty"`
	SubgroupID         *int     `json:"subgroup_id,omitempty"`
	IUCNCategory       string   `json:"iucn_category,omitempty"`
	IUCNID             *int     `json:"iucn_id,omitempty"`
	ScopeCode          string   `json:"scope_code,omitempty"`
	Scope              string   `json:"scope,omitempty"`
	ManagingAuthority  string   `json:"managing_authority,omitempty"`
	SourceReference    string   `json:"source_reference,omitempty"`
	CCAAIDs            string   `json:"ccaa_ids,omitempty"`
	DesignatedYear     *int     `json:"designated_year,omitempty"`
	DecommissionedYear string   `json:"decommissioned_year,omitempty"`
	Decommissioned     *bool    `json:"decommissioned,omitempty"`
	AreaHA             *float64 `json:"area_ha,omitempty"`
	Description        string   `json:"description,omitempty"`
	SourceEPSG         *int     `json:"source_epsg,omitempty"`
	IsRN2000           *bool    `json:"is_rn2000,omitempty"`
	IsENP              *bool    `json:"is_enp,omitempty"`
}

// LayerCheck summarizes the WFS bbox screening result for one protected-area layer (rn2000 or enp).
// InProtectedBBoxMatches is a tri-state boolean: true when complete with >=1 match, false when complete
// with verified 0 matches, and null when truncated or numberMatched was omitted by GeoServer.
type LayerCheck struct {
	Key                    string       `json:"key"`
	Dataset                string       `json:"dataset"`
	WFSLayer               string       `json:"wfs_layer"`
	Description            string       `json:"description"`
	InProtectedBBoxMatches *bool        `json:"in_protected_bbox_matches"`
	NumberMatched          *int         `json:"number_matched,omitempty"`
	NumberReturned         *int         `json:"number_returned,omitempty"`
	Shown                  int          `json:"shown"`
	Truncated              bool         `json:"truncated"`
	Matches                []SiteRecord `json:"matches"`
}

// CheckPointResult is the consolidated response across both RN2000 and ENP layers.
// HasProtectedMatches is null whenever any layer is truncated or lacks numberMatched (incomplete->null
// precedence), true when both layers completed untruncated with at least one match, and false only when
// both layers completed with verified 0 matches. Positive matches remain visible in MatchedLayers and Layers.
type CheckPointResult struct {
	QueryLat            float64      `json:"query_lat"`
	QueryLon            float64      `json:"query_lon"`
	ToleranceM          int          `json:"tolerance_m"`
	QueryBBoxCRS84      [4]float64   `json:"query_bbox_crs84"`
	RetrievedAt         string       `json:"retrieved_at"`
	HasProtectedMatches *bool        `json:"has_protected_matches"`
	MatchedLayerCount   int          `json:"matched_layer_count"`
	MatchedLayers       []string     `json:"matched_layers"`
	TruncatedLayers     []string     `json:"truncated_layers,omitempty"`
	Layers              []LayerCheck `json:"layers"`
	Warnings            []string     `json:"warnings,omitempty"`
	Disclaimer          string       `json:"disclaimer"`
	Source              SourceInfo   `json:"source"`
}

// SearchResult is the response for attribute searches on RN2000:rn2000_2024 or ENP:enp_2024.
type SearchResult struct {
	Dataset        string            `json:"dataset"`
	WFSLayer       string            `json:"wfs_layer"`
	Filters        map[string]string `json:"filters,omitempty"`
	RetrievedAt    string            `json:"retrieved_at"`
	NumberMatched  *int              `json:"number_matched,omitempty"`
	NumberReturned *int              `json:"number_returned,omitempty"`
	Shown          int               `json:"shown"`
	Truncated      bool              `json:"truncated"`
	Sites          []SiteRecord      `json:"sites"`
	Warnings       []string          `json:"warnings,omitempty"`
	Source         SourceInfo        `json:"source"`
}

// SiteLookupResult is the response for an exact site code lookup across RN2000 and/or ENP.
type SiteLookupResult struct {
	Code            string       `json:"code"`
	Dataset         string       `json:"dataset"`
	RetrievedAt     string       `json:"retrieved_at"`
	Count           int          `json:"count"`
	Truncated       bool         `json:"truncated"`
	TruncatedLayers []string     `json:"truncated_layers,omitempty"`
	Matches         []SiteRecord `json:"matches"`
	Warnings        []string     `json:"warnings,omitempty"`
	Source          SourceInfo   `json:"source"`
}

// LayersResult lists the supported MITECO IEPNB GeoServer WFS 2.0.0 layers.
type LayersResult struct {
	Count        int         `json:"count"`
	Layers       []LayerInfo `json:"layers"`
	MetadataNote string      `json:"metadata_note"`
	Source       SourceInfo  `json:"source"`
}
