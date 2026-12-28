// Package forestry searches the forest, drove-road, wetland, forest-inventory, and
// international-designation layers that MITECO publishes through the IEPNB GeoServer (WFS 2.0.0,
// GeoJSON output). It is strictly read-only and sends every request through iepnb.Client.
package forestry

import (
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

const (
	// WFSPath is the only upstream route this client ever requests.
	WFSPath = "/geoserver/wfs"

	// DefaultTimeout bounds one command or tool call.
	DefaultTimeout = 25 * time.Second

	// AttributionText credits the data source, as CC BY 4.0 requires.
	AttributionText = "IEPNB / MITECO"
	// LicenseName is the default license of IEPNB datasets.
	LicenseName = "CC BY 4.0"
	// LicenseURL is the license text.
	LicenseURL = "https://creativecommons.org/licenses/by/4.0/"
	// ReuseNoticeURL is the IEPNB legal notice that declares the license.
	ReuseNoticeURL = "https://iepnb.gob.es/aviso-legal"

	// TransportLocalLoopbackOverride marks responses obtained through NATURA2000_BASE_URL.
	TransportLocalLoopbackOverride = "local_loopback_override"
)

// Paging and point-filter bounds shared by the CLI and the MCP server.
const (
	DefaultLimit   = 20
	MaxLimit       = 200
	MaxOffset      = 1_000_000
	DefaultRadiusM = 1000
	MaxRadiusM     = 50_000
	MaxTextRunes   = 80
	MaxCodeBytes   = 64
)

// Source exposes provenance and license attribution for every response.
type Source struct {
	Attribution    string `json:"attribution"`
	Provider       string `json:"provider"`
	Service        string `json:"service"`
	License        string `json:"license"`
	LicenseURL     string `json:"license_url"`
	ReuseNoticeURL string `json:"reuse_notice_url"`
	Changes        string `json:"changes"`
	Transport      string `json:"transport,omitempty"`
}

func makeSource(loopback bool) Source {
	s := Source{
		Attribution:    AttributionText,
		Provider:       "Ministerio para la Transición Ecológica y el Reto Demográfico (MITECO), Inventario Español del Patrimonio Natural y de la Biodiversidad (IEPNB)",
		Service:        iepnb.DefaultBaseURL + WFSPath,
		License:        LicenseName,
		LicenseURL:     LicenseURL,
		ReuseNoticeURL: ReuseNoticeURL,
		Changes:        "Attributes renamed and normalized by natura2000-cli; blank values and polygon geometries omitted.",
	}
	if loopback {
		s.Transport = TransportLocalLoopbackOverride
	}
	return s
}

// Near is a point filter evaluated as a conservative bounding box.
type Near struct {
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	RadiusM int     `json:"radius_m"`
}

// NearEcho reports the point filter and the exact bounding box sent upstream.
type NearEcho struct {
	Near
	// BBoxCRS84 is [min_lon, min_lat, max_lon, max_lat].
	BBoxCRS84 [4]float64 `json:"bbox_crs84"`
	Note      string     `json:"note"`
}

// Page holds the filters every search shares.
type Page struct {
	Code   string
	Near   *Near
	Limit  int // 0 selects DefaultLimit
	Offset int
}

// ForestQuery filters forest properties.
type ForestQuery struct {
	Page
	Name          string
	Owner         string
	Ownership     string // "public" or "private"
	Province      string
	PublicUtility bool // only forests in the public-utility catalogue (MUP)
}

// ViaQuery filters drove roads.
type ViaQuery struct {
	Page
	Name         string
	Type         string
	Status       string
	Province     string
	Municipality string
}

// WetlandQuery filters Spanish wetland inventory records.
type WetlandQuery struct {
	Page
	Name   string
	Region string
}

// DesignationQuery filters international designations. An empty Type searches all three.
type DesignationQuery struct {
	Page
	Name   string
	Type   string
	Region string
}

// InventoryQuery filters National Forest Inventory plots.
type InventoryQuery struct {
	Page
	Province     string
	Municipality string
	Species      string
}

// Result is one page of normalized records. NumberMatched and Truncated are null when
// upstream did not report a usable total; they are never guessed.
type Result[T any] struct {
	Dataset        string            `json:"dataset"`
	WFSLayers      []string          `json:"wfs_layers"`
	Filters        map[string]string `json:"filters,omitempty"`
	Near           *NearEcho         `json:"near,omitempty"`
	NumberMatched  *int              `json:"number_matched"`
	NumberReturned int               `json:"number_returned"`
	Offset         int               `json:"offset"`
	Limit          int               `json:"limit"`
	Truncated      *bool             `json:"truncated"`
	NextOffset     *int              `json:"next_offset,omitempty"`
	Records        []T               `json:"records"`
	Warnings       []string          `json:"warnings,omitempty"`
	RetrievedAt    string            `json:"retrieved_at"`
	Source         Source            `json:"source"`
}

// Forest is one forest property. Boolean flags are present only when upstream sets them:
// IEPNB stores 1 or null, so an absent flag means "not recorded", not "no".
type Forest struct {
	Code                string   `json:"code,omitempty"`
	PropertyID          string   `json:"property_id,omitempty"`
	Name                string   `json:"name,omitempty"`
	RegionalCode        string   `json:"regional_code,omitempty"`
	Elenco              string   `json:"elenco,omitempty"`
	Provinces           []string `json:"provinces,omitempty"`
	Owner               string   `json:"owner,omitempty"`
	OwnershipClass      string   `json:"ownership_class,omitempty"`
	LegalStatus         string   `json:"legal_status,omitempty"`
	PublicUtility       *bool    `json:"public_utility,omitempty"`
	CatalogueNumber     *int     `json:"catalogue_number,omitempty"`
	CatalogueAreaHa     *float64 `json:"catalogue_area_ha,omitempty"`
	MappedAreaHa        *float64 `json:"mapped_area_ha,omitempty"`
	DeclaredOn          string   `json:"declared_on,omitempty"`
	CatalogueResolvedOn string   `json:"catalogue_resolved_on,omitempty"`
	CatalogueResolution string   `json:"catalogue_resolution,omitempty"`
	Demarcated          *bool    `json:"demarcated,omitempty"`
	BoundaryMarked      *bool    `json:"boundary_marked,omitempty"`
	ManagementBoard     *bool    `json:"management_board,omitempty"`
	Certified           *bool    `json:"certified,omitempty"`
	CertificationScheme string   `json:"certification_scheme,omitempty"`
}

// Via is one drove road (vía pecuaria) record.
type Via struct {
	Code             string   `json:"code,omitempty"`
	Name             string   `json:"name,omitempty"`
	Type             string   `json:"type,omitempty"`
	Status           string   `json:"status,omitempty"`
	NationalNetwork  string   `json:"national_network,omitempty"`
	RoyalDroveRoad   string   `json:"royal_drove_road,omitempty"`
	LengthM          *float64 `json:"length_m,omitempty"`
	MunicipalityCode string   `json:"municipality_code,omitempty"`
	Province         string   `json:"province,omitempty"`
	ProvinceCode     string   `json:"province_code,omitempty"`
	Region           string   `json:"region,omitempty"`
	ClassifiedOn     string   `json:"classified_on,omitempty"`
	Notes            string   `json:"notes,omitempty"`
}

// Wetland is one Spanish wetland inventory record: a wetland, or one of its subunits.
type Wetland struct {
	Code          string   `json:"code,omitempty"`
	Name          string   `json:"name,omitempty"`
	AreaHa        *float64 `json:"area_ha,omitempty"`
	SubunitCode   string   `json:"subunit_code,omitempty"`
	SubunitName   string   `json:"subunit_name,omitempty"`
	SubunitAreaHa *float64 `json:"subunit_area_ha,omitempty"`
	RegionCode    string   `json:"region_code,omitempty"`
	Region        string   `json:"region,omitempty"`
}

// Designation is one Ramsar site, biosphere reserve, or UNESCO geopark.
type Designation struct {
	Type           string   `json:"type"`
	Code           string   `json:"code,omitempty"`
	NationalCode   string   `json:"national_code,omitempty"`
	SiteID         string   `json:"site_id,omitempty"`
	InspireCode    string   `json:"inspire_code,omitempty"`
	Name           string   `json:"name,omitempty"`
	Figure         string   `json:"figure,omitempty"`
	Regions        []string `json:"regions,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	DesignatedYear *int     `json:"designated_year,omitempty"`
	Withdrawn      *bool    `json:"withdrawn,omitempty"`
	WithdrawnYear  string   `json:"withdrawn_year,omitempty"`
	OfficialAreaHa *float64 `json:"official_area_ha,omitempty"`
}

// PlotSpecies is one of up to three dominant tree species in a plot.
type PlotSpecies struct {
	Code             string `json:"code"`
	OccupancyTenths  *int   `json:"occupancy_tenths,omitempty"`
	DevelopmentStage *int   `json:"development_stage,omitempty"`
}

// Plot is one processed plot of the Fourth National Forest Inventory (IFN4).
type Plot struct {
	Code                string        `json:"code,omitempty"`
	Estadillo           string        `json:"estadillo,omitempty"`
	Class               string        `json:"class,omitempty"`
	Subclass            string        `json:"subclass,omitempty"`
	Stratum             string        `json:"stratum,omitempty"`
	Province            string        `json:"province,omitempty"`
	ProvinceCode        string        `json:"province_code,omitempty"`
	MunicipalityCode    string        `json:"municipality_code,omitempty"`
	Lat                 *float64      `json:"lat,omitempty"`
	Lon                 *float64      `json:"lon,omitempty"`
	Species             []PlotSpecies `json:"species,omitempty"`
	CanopyCoverPct      *int          `json:"canopy_cover_pct,omitempty"`
	TreesPerHa          *float64      `json:"trees_per_ha,omitempty"`
	SaplingsPerHa       *float64      `json:"saplings_per_ha,omitempty"`
	BasalAreaM2Ha       *float64      `json:"basal_area_m2_ha,omitempty"`
	VolumeOverBarkM3Ha  *float64      `json:"volume_over_bark_m3_ha,omitempty"`
	VolumeUnderBarkM3Ha *float64      `json:"volume_under_bark_m3_ha,omitempty"`
	AnnualIncrementM3Ha *float64      `json:"annual_increment_m3_ha,omitempty"`
	FirewoodM3Ha        *float64      `json:"firewood_m3_ha,omitempty"`
	BiomassTHa          *float64      `json:"biomass_t_ha,omitempty"`
	CarbonTHa           *float64      `json:"carbon_t_ha,omitempty"`
	MeanDiameterMM      *float64      `json:"mean_diameter_mm,omitempty"`
	DominantHeightM     *float64      `json:"dominant_height_m,omitempty"`
	TreeSpeciesCount    *float64      `json:"tree_species_count,omitempty"`
	ShrubSpeciesCount   *float64      `json:"shrub_species_count,omitempty"`
	DeadwoodDM3Ha       *float64      `json:"deadwood_dm3_ha,omitempty"`
	FuelModel           *int          `json:"fuel_model,omitempty"`
	FuelModelText       string        `json:"fuel_model_description,omitempty"`
}

// The error types are shared with the protected-area commands, so exit codes and MCP error codes
// are classified in one place.
type (
	ValidationError = iepnb.ValidationError
	NotFoundError   = iepnb.NotFoundError
	UpstreamError   = iepnb.UpstreamError
)
