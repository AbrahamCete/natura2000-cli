package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

func (a *App) runForests(ctx context.Context, args []string) int {
	var q forestry.ForestQuery
	s := newSearchFlags("forests", &q.Page)
	s.text("name", &q.Name)
	s.text("owner", &q.Owner)
	s.text("ownership", &q.Ownership)
	s.text("province", &q.Province)
	s.boolean("mup", &q.PublicUtility)
	return runSearch(ctx, a, s, args, forestLines, func(ctx context.Context) (*forestry.Result[forestry.Forest], error) {
		return forestry.New(a.Client).Forests(ctx, q)
	})
}

func (a *App) runVias(ctx context.Context, args []string) int {
	var q forestry.ViaQuery
	s := newSearchFlags("vias", &q.Page)
	s.text("name", &q.Name)
	s.text("type", &q.Type)
	s.text("status", &q.Status)
	s.text("province", &q.Province)
	s.text("municipality", &q.Municipality)
	return runSearch(ctx, a, s, args, viaLines, func(ctx context.Context) (*forestry.Result[forestry.Via], error) {
		return forestry.New(a.Client).Vias(ctx, q)
	})
}

func (a *App) runWetlands(ctx context.Context, args []string) int {
	var q forestry.WetlandQuery
	s := newSearchFlags("wetlands", &q.Page)
	s.text("name", &q.Name)
	s.text("region", &q.Region)
	return runSearch(ctx, a, s, args, wetlandLines, func(ctx context.Context) (*forestry.Result[forestry.Wetland], error) {
		return forestry.New(a.Client).Wetlands(ctx, q)
	})
}

func (a *App) runDesignations(ctx context.Context, args []string) int {
	var q forestry.DesignationQuery
	s := newSearchFlags("designations", &q.Page)
	s.text("name", &q.Name)
	s.text("type", &q.Type)
	s.text("region", &q.Region)
	return runSearch(ctx, a, s, args, designationLines, func(ctx context.Context) (*forestry.Result[forestry.Designation], error) {
		return forestry.New(a.Client).Designations(ctx, q)
	})
}

func (a *App) runInventory(ctx context.Context, args []string) int {
	var q forestry.InventoryQuery
	s := newSearchFlags("inventory", &q.Page)
	s.text("province", &q.Province)
	s.text("municipality", &q.Municipality)
	s.text("species", &q.Species)
	return runSearch(ctx, a, s, args, plotLines, func(ctx context.Context) (*forestry.Result[forestry.Plot], error) {
		return forestry.New(a.Client).Inventory(ctx, q)
	})
}

// searchFlags declares the flags shared by every forestry search command.
type searchFlags struct {
	fs                            *flag.FlagSet
	page                          *forestry.Page
	lat, lon                      nonEmptyStringFlag
	radius, limit, offset         strictBase10IntFlag
	human                         bool
	timeout                       time.Duration
	valFlags, boolFlags, numFlags map[string]bool
}

func newSearchFlags(name string, page *forestry.Page) *searchFlags {
	s := &searchFlags{
		fs: newFlagSet(name), page: page,
		lat:      nonEmptyStringFlag{name: "lat"},
		lon:      nonEmptyStringFlag{name: "lon"},
		radius:   strictBase10IntFlag{name: "radius-m", val: forestry.DefaultRadiusM, min: 1, max: forestry.MaxRadiusM},
		limit:    strictBase10IntFlag{name: "limit", val: forestry.DefaultLimit, min: 1, max: forestry.MaxLimit},
		offset:   strictBase10IntFlag{name: "offset", max: forestry.MaxOffset},
		valFlags: map[string]bool{}, boolFlags: map[string]bool{}, numFlags: map[string]bool{},
	}
	s.text("code", &page.Code)
	for name, v := range map[string]flag.Value{"lat": &s.lat, "lon": &s.lon, "radius-m": &s.radius, "limit": &s.limit, "offset": &s.offset} {
		s.fs.Var(v, name, "")
		accept(s.valFlags, name)
		accept(s.numFlags, name)
	}
	s.boolean("human", &s.human)
	s.fs.DurationVar(&s.timeout, "timeout", defaultCommandTimeout, "")
	accept(s.valFlags, "timeout")
	return s
}

func accept(set map[string]bool, name string) { set["--"+name], set["-"+name] = true, true }

func (s *searchFlags) text(name string, dst *string) {
	s.fs.Func(name, "", func(raw string) error {
		v := nonEmptyStringFlag{name: name}
		if err := v.Set(raw); err != nil {
			return err
		}
		*dst = v.val
		return nil
	})
	accept(s.valFlags, name)
}

func (s *searchFlags) boolean(name string, dst *bool) {
	s.fs.BoolVar(dst, name, false, "")
	accept(s.boolFlags, name)
}

func (s *searchFlags) parse(args []string) error {
	// Hidden runes are refused before any message can quote them, so that they cannot split a
	// secret marker that the redaction below looks for.
	for _, arg := range args {
		if safe.HasInvalidInput(arg) {
			return &iepnb.ValidationError{Message: "arguments contain control, bidirectional, or invisible characters"}
		}
	}
	pos, err := parseFlags(s.fs, args, s.boolFlags, s.valFlags, s.numFlags)
	if err != nil {
		return &iepnb.ValidationError{Message: safe.Redact(err.Error())}
	}
	if len(pos) > 0 {
		return &iepnb.ValidationError{Message: fmt.Sprintf("%s does not accept positional arguments (run 'natura2000 help %s')", s.fs.Name(), s.fs.Name())}
	}
	if s.timeout <= 0 {
		return &iepnb.ValidationError{Message: "--timeout must be greater than 0"}
	}
	s.page.Limit, s.page.Offset = s.limit.val, s.offset.val
	if s.lat.set != s.lon.set {
		return &iepnb.ValidationError{Message: "--lat and --lon must be given together"}
	}
	if !s.lat.set {
		radiusGiven := false
		s.fs.Visit(func(f *flag.Flag) { radiusGiven = radiusGiven || f.Name == "radius-m" })
		if radiusGiven {
			return &iepnb.ValidationError{Message: "--radius-m requires --lat and --lon"}
		}
		return nil
	}
	s.page.Near, err = forestry.ParseNear(s.lat.val, s.lon.val, s.radius.val)
	return err
}

func runSearch[T any](ctx context.Context, a *App, s *searchFlags, args []string, lines func(T) []string, query func(context.Context) (*forestry.Result[T], error)) int {
	if err := s.parse(args); err != nil {
		return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	res, err := query(reqCtx)
	if err == nil {
		if s.human {
			err = renderResultHuman(reqCtx, a.Stdout, res, lines)
		} else {
			err = writeForestryJSON(reqCtx, a.Stdout, res)
		}
	}
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, s.human, err)
	}
	return ExitOK
}

const sharedFlagsHelp = `
Shared flags:
  --code <code>      Exact code; exits with code 3 when no record has it. Several records
                     can share one code
  --lat <deg>        WGS 84 latitude of a point filter, 26 to 45 (requires --lon)
  --lon <deg>        WGS 84 longitude of a point filter, -20 to 6 (requires --lat)
  --radius-m <n>     Point filter radius in meters, 1 to 50000 (default 1000)
  --limit <n>        Page size, 1 to 200 (default 20)
  --offset <n>       Records to skip (default 0); use next_offset for the next page
  --human            Terminal-safe text with source attribution (default: JSON)
  --timeout <dur>    Deadline for the whole command (default 25s)

Text filters match a substring and ignore case and accents. Point filters match by
bounding-box overlap, so some records may lie outside the radius: this is a screening aid,
not a legal boundary check.
`

var forestryHelp = map[string]string{
	"forests": `Usage: natura2000 forests [filters]
Search forest properties. All filters are optional and combine with AND.

  --name <text>        Forest name contains this text
  --owner <text>       Owner name contains this text
  --ownership <class>  ` + strings.Join(forestry.OwnershipValues(), " | ") + `
  --province <name>    Province name or two-digit INE code
  --mup                Only public-utility forests (Montes de Utilidad Pública)

Catalogue codes can repeat across properties, so --code may return several records. It also
accepts a property_id, which is unique.

An absent flag or area in the output means "not recorded".
` + sharedFlagsHelp + `
Example: natura2000 forests --province Madrid --mup --owner rascafria
`,
	"vias": `Usage: natura2000 vias [filters]
Search drove roads. All filters are optional and combine with AND.

  --name <text>          Drove-road name contains this text
  --type <type>          ` + strings.Join(forestry.ViaTypeValues(), " | ") + `
  --status <status>      ` + strings.Join(forestry.ViaStatusValues(), " | ") + `
  --province <name>      Province name or two-digit INE code
  --municipality <code>  Five-digit INE municipality code

Each record has one status: a demarcated road is not also listed as classified.
Covers 37 of 50 provinces, so no match does not prove that no road exists.
` + sharedFlagsHelp + `
Example: natura2000 vias --municipality 47186 --type canada
`,
	"wetlands": `Usage: natura2000 wetlands [filters]
Search the Spanish Wetland Inventory. Each record is a wetland or one of its subunits.
Covers 10 of 17 autonomous communities, so no match does not prove that none exists.

  --name <text>      Wetland or subunit name contains this text
  --region <name>    Autonomous community
` + sharedFlagsHelp + `
Example: natura2000 wetlands --region Andalucía --name dulce
`,
	"designations": `Usage: natura2000 designations [filters]
Search international designations.

  --type <type>      ` + strings.Join(forestry.DesignationTypeValues(), " | ") + ` (default: all three)
  --name <text>      Site name contains this text
  --region <name>    Autonomous community

For Red Natura 2000 and protected natural areas, use 'rn2000', 'enp', 'site', or 'check'.
` + sharedFlagsHelp + `
Example: natura2000 designations --type ramsar --region Extremadura
`,
	"inventory": `Usage: natura2000 inventory [filters]
Search processed plots of the Fourth National Forest Inventory (IFN4).

  --province <name>      Province name or two-digit INE code
  --municipality <code>  Five-digit INE municipality code
  --species <code>       IFN tree species code, in any of the plot's three main species

Plot codes have the form province-estadillo-class-subclass, such as 28-0003-A-1.
Covers 42 of 50 provinces (none in Andalucía). IFN4 measurement units are inferred, because the upstream service does not state them.
` + sharedFlagsHelp + `
Example: natura2000 inventory --province Madrid --species 21 --limit 5
`,
}
