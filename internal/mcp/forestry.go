package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

// forestrySpec couples a tool's schema with its handler, so the two cannot drift apart.
type forestrySpec struct {
	name        string
	description string
	properties  map[string]any
	call        func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error)
}

func textProp(description string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "maxLength": forestry.MaxTextRunes, "description": description + " Matched as a substring, ignoring case and accents."}
}

func enumProp(description string, values []string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": description}
}

func stringProp(description string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": description}
}

// withPaging adds the properties every search shares.
func withPaging(codeHelp string, props map[string]any) map[string]any {
	props["code"] = map[string]any{"type": "string", "minLength": 1, "maxLength": forestry.MaxCodeBytes, "description": codeHelp + " Returns a not_found tool error when no record has it."}
	props["lat"] = map[string]any{"type": "number", "minimum": 26, "maximum": 45, "description": "WGS 84 latitude of a point filter. Requires lon."}
	props["lon"] = map[string]any{"type": "number", "minimum": -20, "maximum": 6, "description": "WGS 84 longitude of a point filter. Requires lat."}
	props["radius_m"] = map[string]any{"type": "integer", "minimum": 1, "maximum": forestry.MaxRadiusM, "description": fmt.Sprintf("Point filter radius in meters (default %d). Matching uses bounding-box overlap, so some records may lie outside the radius.", forestry.DefaultRadiusM)}
	props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": forestry.MaxLimit, "description": fmt.Sprintf("Page size (default %d).", forestry.DefaultLimit)}
	props["offset"] = map[string]any{"type": "integer", "minimum": 0, "maximum": forestry.MaxOffset, "description": "Records to skip (default 0). Use next_offset from the previous page."}
	return props
}

const provinceHelp = "Spanish province name or two-digit INE code, such as Madrid or 28. Island names also work; only the forest layer can narrow to one island."

var forestrySpecs = []forestrySpec{
	{
		name:        "natura2000_search_forests",
		description: "Search Spanish forest properties, including the public-utility catalogue (MUP), from IEPNB/MITECO. Returns attributes only, without geometries. An absent flag or area means not recorded.",
		properties: withPaging("Exact catalogue code (such as UPES1200039), which several properties can share, or property_id, which is unique.", map[string]any{
			"name":           textProp("Forest name."),
			"owner":          textProp("Owner name, such as a town council."),
			"ownership":      enumProp("Ownership class.", forestry.OwnershipValues()),
			"province":       stringProp(provinceHelp),
			"public_utility": map[string]any{"type": "boolean", "description": "Set to true to return only public-utility forests (MUP). false applies no filter."},
		}),
		call: func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error) {
			q := forestry.ForestQuery{Page: args.page(), Name: args.text("name"), Owner: args.text("owner"), Ownership: args.text("ownership"), Province: args.text("province"), PublicUtility: args.boolean("public_utility")}
			if err := args.err(); err != nil {
				return nil, err
			}
			return client.Forests(ctx, q)
		},
	},
	{
		name:        "natura2000_search_vias_pecuarias",
		description: "Search Spanish drove roads (vías pecuarias) of the general network (RGVP) from IEPNB/MITECO: type, legal status, length, and municipality. Covers 37 of 50 provinces.",
		properties: withPaging("Exact drove-road code, such as 47186010107.", map[string]any{
			"name":         textProp("Drove-road name."),
			"type":         enumProp("Drove-road type.", forestry.ViaTypeValues()),
			"status":       enumProp("Current legal status. Each record has one status: a demarcated road is not also listed as classified.", forestry.ViaStatusValues()),
			"province":     stringProp(provinceHelp),
			"municipality": map[string]any{"type": "string", "minLength": 4, "maxLength": 5, "pattern": "^[0-9]{4,5}$", "description": "Five-digit INE municipality code, such as 47186."},
		}),
		call: func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error) {
			q := forestry.ViaQuery{Page: args.page(), Name: args.text("name"), Type: args.text("type"), Status: args.text("status"), Province: args.text("province"), Municipality: args.text("municipality")}
			if err := args.err(); err != nil {
				return nil, err
			}
			return client.Vias(ctx, q)
		},
	},
	{
		name:        "natura2000_search_wetlands",
		description: "Search the Spanish Wetland Inventory (IEZH) from IEPNB/MITECO. Each record is a wetland or one of its subunits. Covers 10 of 17 autonomous communities.",
		properties: withPaging("Exact inventory code, such as IH120006.", map[string]any{
			"name":   textProp("Wetland or subunit name."),
			"region": stringProp("Autonomous community name, such as Andalucía."),
		}),
		call: func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error) {
			q := forestry.WetlandQuery{Page: args.page(), Name: args.text("name"), Region: args.text("region")}
			if err := args.err(); err != nil {
				return nil, err
			}
			return client.Wetlands(ctx, q)
		},
	},
	{
		name:        "natura2000_search_designations",
		description: "Search international designations in Spain from IEPNB/MITECO: Ramsar wetlands, UNESCO biosphere reserves (mab), and UNESCO geoparks. For Red Natura 2000 and protected natural areas use natura2000_search_rn2000 or natura2000_search_enp.",
		properties: withPaging("Exact site code, national code, or site id, such as 1255_RAMSAR.", map[string]any{
			"name":   textProp("Site name."),
			"type":   enumProp("Designation type. Omit to search all three.", forestry.DesignationTypeValues()),
			"region": stringProp("Autonomous community name, such as Canarias."),
		}),
		call: func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error) {
			q := forestry.DesignationQuery{Page: args.page(), Name: args.text("name"), Type: args.text("type"), Region: args.text("region")}
			if err := args.err(); err != nil {
				return nil, err
			}
			return client.Designations(ctx, q)
		},
	},
	{
		name:        "natura2000_search_inventory",
		description: "Search processed plots of the Fourth National Forest Inventory (IFN4) from IEPNB/MITECO: species codes, volume, biomass, and carbon per hectare. Has no Andalusian provinces. " + forestry.InventoryUnitsNote,
		properties: withPaging("Exact plot code province-estadillo-class-subclass, such as 28-0003-A-1.", map[string]any{
			"province":     stringProp(provinceHelp),
			"municipality": map[string]any{"type": "string", "minLength": 4, "maxLength": 5, "pattern": "^[0-9]{4,5}$", "description": "Five-digit INE municipality code, such as 28018."},
			"species":      map[string]any{"type": "string", "minLength": 1, "maxLength": 3, "pattern": "^[0-9]{1,3}$", "description": "Numeric IFN tree species code, such as 21. Matches any of the plot's three main species."},
		}),
		call: func(ctx context.Context, client *forestry.Client, args forestryArgs) (any, error) {
			q := forestry.InventoryQuery{Page: args.page(), Province: args.text("province"), Municipality: args.text("municipality"), Species: args.text("species")}
			if err := args.err(); err != nil {
				return nil, err
			}
			return client.Inventory(ctx, q)
		},
	},
}

const pointCaveat = " Point filters compare bounding boxes: a screening aid, not a legal boundary check."

func forestryToolDefinitions(annotations toolAnnotations) []toolDefinition {
	out := make([]toolDefinition, len(forestrySpecs))
	for i, spec := range forestrySpecs {
		out[i] = toolDefinition{
			Name:        spec.name,
			Description: spec.description + pointCaveat,
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           spec.properties,
			},
			Annotations: annotations,
		}
	}
	return out
}

// callForestryTool runs a forestry tool. It reports false when name is not one of them.
func callForestryTool(ctx context.Context, client *iepnb.Client, limiter *toolRateLimiter, id json.RawMessage, name string, rawArgs json.RawMessage) (rpcResponse, bool) {
	for _, spec := range forestrySpecs {
		if spec.name == name {
			return spec.run(ctx, client, limiter, id, rawArgs), true
		}
	}
	return rpcResponse{}, false
}

func (spec forestrySpec) run(ctx context.Context, client *iepnb.Client, limiter *toolRateLimiter, id json.RawMessage, rawArgs json.RawMessage) rpcResponse {
	allowed := make(map[string]bool, len(spec.properties))
	for name := range spec.properties {
		allowed[name] = true
	}
	fields, err := parseStrictArgs(rawArgs, allowed)
	if err != nil {
		return invalidParamsError(id, err.Error())
	}
	var paceErr error
	pacer := forestry.WithPacer(func(ctx context.Context) error {
		if limiter != nil {
			paceErr = limiter.wait(ctx)
		}
		return paceErr
	})
	res, err := spec.call(ctx, forestry.New(client, pacer), forestryArgs{raw: fields, props: spec.properties, first: new(error)})
	if err != nil {
		// A refusal by the limiter itself must not extend the cooldown.
		if limiter != nil && paceErr == nil {
			limiter.recordUpstreamError(err)
		}
		return mapDomainError(id, err)
	}
	// Records can hold zero-width and filler runes, which toolJSONResponse leaves raw.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(res); err != nil {
		return mapDomainError(id, err)
	}
	return toolJSONResponse(id, json.RawMessage(safe.WireEscapeJSON(buf.Bytes())), false)
}

// forestryArgs decodes arguments and keeps the first error, so that a handler can read every
// argument and check once before any network I/O.
type forestryArgs struct {
	raw   map[string]json.RawMessage
	props map[string]any // the tool schema, which text arguments must satisfy
	first *error
}

func (a forestryArgs) err() error { return *a.first }

func (a forestryArgs) fail(err error) {
	if *a.first == nil {
		*a.first = &iepnb.ValidationError{Message: err.Error()}
	}
}

func (a forestryArgs) text(name string) string {
	raw, ok := a.raw[name]
	if !ok {
		return ""
	}
	prop, _ := a.props[name].(map[string]any)
	var s string
	var err error
	if values, ok := prop["enum"].([]string); ok {
		s, err = decodeSchemaEnum(raw, name, values)
	} else {
		maxLen, _ := prop["maxLength"].(int)
		s, err = decodeSchemaString(raw, name, 1, maxLen)
	}
	if err != nil {
		a.fail(err)
	}
	return s
}

func (a forestryArgs) boolean(name string) bool {
	raw, ok := a.raw[name]
	if !ok {
		return false
	}
	switch string(trimJSONWhitespace(raw)) {
	case "true":
		return true
	case "false":
	default:
		a.fail(fmt.Errorf("argument %q must be a boolean", name))
	}
	return false
}

func (a forestryArgs) integer(name string, def, minVal, maxVal int) int {
	raw, ok := a.raw[name]
	if !ok {
		return def
	}
	n, err := decodeIntegral(raw, name, minVal, maxVal)
	if err != nil {
		a.fail(err)
	}
	return n
}

func (a forestryArgs) page() forestry.Page {
	pg := forestry.Page{
		Code:   a.text("code"),
		Limit:  a.integer("limit", forestry.DefaultLimit, 1, forestry.MaxLimit),
		Offset: a.integer("offset", 0, 0, forestry.MaxOffset),
	}
	radius := a.integer("radius_m", forestry.DefaultRadiusM, 1, forestry.MaxRadiusM)
	lat, hasLat := a.raw["lat"]
	lon, hasLon := a.raw["lon"]
	_, hasRadius := a.raw["radius_m"]
	switch {
	case hasLat != hasLon:
		a.fail(errors.New("lat and lon must be given together"))
	case hasRadius && !hasLat:
		a.fail(errors.New("radius_m requires lat and lon"))
	case hasLat && a.err() == nil:
		// The raw number tokens are validated exactly. A JSON string is not a number token.
		near, err := forestry.ParseNear(string(trimJSONWhitespace(lat)), string(trimJSONWhitespace(lon)), radius)
		if err != nil {
			a.fail(err)
		}
		pg.Near = near
	}
	return pg
}
