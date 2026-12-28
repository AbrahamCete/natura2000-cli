package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

const defaultCommandTimeout = 25 * time.Second

// App encapsulates CLI dependencies for testable execution.
type App struct {
	Version string
	Client  *iepnb.Client
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	RunMCP  func(ctx context.Context, client *iepnb.Client, in io.Reader, out io.Writer) error
}

type nonEmptyStringFlag struct {
	name string
	val  string
	set  bool
}

func (f *nonEmptyStringFlag) String() string { return f.val }

func (f *nonEmptyStringFlag) Set(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("--%s contains invalid UTF-8", f.name)
	}
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("--%s must not be empty", f.name)
	}
	f.val = s
	f.set = true
	return nil
}

type strictBase10IntFlag struct {
	name string
	val  int
	min  int
	max  int
}

func (f *strictBase10IntFlag) String() string { return strconv.Itoa(f.val) }

func (f *strictBase10IntFlag) Set(s string) error {
	if len(s) == 0 || (len(s) > 1 && s[0] == '0') {
		return fmt.Errorf("--%s must be a base-10 integer between %d and %d", f.name, f.min, f.max)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return fmt.Errorf("--%s must be a base-10 integer between %d and %d", f.name, f.min, f.max)
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < int64(f.min) || n > int64(f.max) {
		return fmt.Errorf("--%s must be between %d and %d", f.name, f.min, f.max)
	}
	f.val = int(n)
	return nil
}

type exactDecimalFlag struct {
	name         string
	minInt       int64
	maxInt       int64
	exclusiveMin bool
	raw          string
	val          float64
	set          bool
}

func (f *exactDecimalFlag) String() string {
	if !f.set {
		return ""
	}
	return f.raw
}

func (f *exactDecimalFlag) Set(s string) error {
	v, err := iepnb.ParseExactDecimalInRange(s, f.minInt, f.maxInt, f.exclusiveMin)
	if err != nil {
		if f.exclusiveMin {
			return fmt.Errorf("--%s must be a decimal number greater than %d and at most %d (%v)", f.name, f.minInt, f.maxInt, err)
		}
		return fmt.Errorf("--%s must be a decimal number between %d and %d (%v)", f.name, f.minInt, f.maxInt, err)
	}
	f.raw = s
	f.val = v
	f.set = true
	return nil
}

// Run executes the CLI command and returns a stable exit code (0/1/2/3).
func (a *App) Run(ctx context.Context, args []string) int {
	if a.Client == nil {
		a.Client = iepnb.NewClient()
	}
	if a.Version == "" {
		a.Version = "dev"
	}

	for _, arg := range args {
		if !utf8.ValidString(arg) {
			return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), &iepnb.ValidationError{Message: "arguments contain invalid UTF-8"})
		}
	}

	if len(args) == 0 {
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeErrorContext(ctx, a.Stderr, false, err)
		}
		return ExitOK
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "--help":
		if len(rest) > 0 {
			return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(rest), &iepnb.ValidationError{Message: fmt.Sprintf("unexpected argument %q for %s", rest[0], cmd)})
		}
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeErrorContext(ctx, a.Stderr, false, err)
		}
		return ExitOK
	case "help":
		return a.runHelp(ctx, rest)
	case "version", "--version":
		return a.runVersion(ctx, rest)
	case "layers":
		return a.runLayers(ctx, rest)
	case "check":
		return a.runCheck(ctx, rest)
	case "rn2000":
		return a.runRN2000(ctx, rest)
	case "enp":
		return a.runENP(ctx, rest)
	case "site":
		return a.runSite(ctx, rest)
	case "forests":
		return a.runForests(ctx, rest)
	case "vias":
		return a.runVias(ctx, rest)
	case "wetlands":
		return a.runWetlands(ctx, rest)
	case "designations":
		return a.runDesignations(ctx, rest)
	case "inventory":
		return a.runInventory(ctx, rest)
	case "mcp":
		return a.runMCP(ctx, rest)
	default:
		return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), &iepnb.ValidationError{Message: fmt.Sprintf("unknown command %q (run 'natura2000 help' for usage)", cmd)})
	}
}

func (a *App) runHelp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		if err := writeUsageContext(ctx, a.Stdout); err != nil {
			return writeErrorContext(ctx, a.Stderr, false, err)
		}
		return ExitOK
	}
	if len(args) > 1 {
		return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), &iepnb.ValidationError{Message: "help accepts at most one command name"})
	}
	if strings.HasPrefix(args[0], "-") {
		return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), &iepnb.ValidationError{Message: fmt.Sprintf("unknown flag %q for help", args[0])})
	}
	text, ok := commandHelpText(args[0])
	if !ok {
		return writeErrorContext(ctx, a.Stderr, false, &iepnb.ValidationError{Message: fmt.Sprintf("unknown help topic %q", args[0])})
	}
	if err := writeBytesContext(ctx, a.Stdout, []byte(text)); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runVersion(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("version")
	var human bool
	fs.BoolVar(&human, "human", false, "human-readable output")
	pos, err := parseFlags(fs, args, map[string]bool{"--human": true, "-human": true}, nil, nil)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if len(pos) > 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("unexpected argument %q", pos[0])})
	}
	if human {
		if err := writeBytesContext(ctx, a.Stdout, []byte(fmt.Sprintf("natura2000-cli %s\n", sanitizeText(a.Version)))); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, map[string]string{"name": "natura2000-cli", "version": a.Version}); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runLayers(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("layers")
	var human bool
	fs.BoolVar(&human, "human", false, "human-readable output")
	pos, err := parseFlags(fs, args, map[string]bool{"--human": true, "-human": true}, nil, nil)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if len(pos) > 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("unexpected argument %q", pos[0])})
	}
	res := forestry.New(a.Client).Catalog()
	if human {
		if err := renderLayersHuman(ctx, a.Stdout, res); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, res); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runCheck(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("check")
	lat := &exactDecimalFlag{name: "lat", minInt: -90, maxInt: 90}
	lon := &exactDecimalFlag{name: "lon", minInt: -180, maxInt: 180}
	tol := &strictBase10IntFlag{name: "tolerance-m", val: iepnb.DefaultCheckToleranceM, min: iepnb.MinCheckToleranceM, max: iepnb.MaxCheckToleranceM}
	limit := &strictBase10IntFlag{name: "limit", val: iepnb.DefaultCheckLimit, min: 1, max: iepnb.MaxCheckLimit}
	var (
		human   bool
		timeout time.Duration
	)
	fs.Var(lat, "lat", "WGS84 latitude in Spain [26, 45]")
	fs.Var(lon, "lon", "WGS84 longitude in Spain [-20, 6]")
	fs.Var(tol, "tolerance-m", "screening bounding-box half-width in meters (1-5000)")
	fs.Var(limit, "limit", "maximum features to return per layer (1-100)")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--tolerance-m": true, "-tolerance-m": true,
		"--limit": true, "-limit": true,
		"--timeout": true, "-timeout": true,
	}
	numFlags := map[string]bool{
		"--lat": true, "-lat": true,
		"--lon": true, "-lon": true,
		"--tolerance-m": true, "-tolerance-m": true,
		"--limit": true, "-limit": true,
	}
	pos, err := parseFlags(fs, args, boolFlags, valFlags, numFlags)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("check does not accept positional arguments (got %q)", pos[0])})
	}
	if !lat.set || !lon.set {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "--lat and --lon are required"})
	}
	latVal, lonVal, err := iepnb.ParseExactSpainCoords(lat.raw, lon.raw)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}
	opts := iepnb.CheckPointOptions{
		Lat:        latVal,
		Lon:        lonVal,
		ToleranceM: tol.val,
		Limit:      limit.val,
	}
	if err := iepnb.ValidateCheckPointOptions(opts); err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.CheckPoint(reqCtx, opts)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}
	if human {
		if err := renderCheckPointHuman(ctx, a.Stdout, res); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, res); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runRN2000(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("rn2000")
	query := &nonEmptyStringFlag{name: "query"}
	siteType := &nonEmptyStringFlag{name: "type"}
	scope := &nonEmptyStringFlag{name: "scope"}
	limit := &strictBase10IntFlag{name: "limit", val: iepnb.DefaultSearchLimit, min: 1, max: iepnb.MaxSearchLimit}
	var (
		human   bool
		timeout time.Duration
	)
	fs.Var(query, "query", "case-insensitive site name substring")
	fs.Var(siteType, "type", "RN2000 designation type: A (ZEPA), B (LIC/ZEC), C (LIC/ZEC + ZEPA), zepa, lic, zec, both")
	fs.Var(scope, "scope", "scope: terrestre, marino, mixto (or terrestrial, marine, mixed)")
	fs.Var(limit, "limit", "maximum sites to return (1-200)")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--query": true, "-query": true,
		"--type": true, "-type": true,
		"--scope": true, "-scope": true,
		"--limit": true, "-limit": true,
		"--timeout": true, "-timeout": true,
	}
	numFlags := map[string]bool{"--limit": true, "-limit": true}
	pos, err := parseFlags(fs, args, boolFlags, valFlags, numFlags)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("rn2000 does not accept positional arguments (got %q; use --query)", pos[0])})
	}
	opts := iepnb.SearchRN2000Options{
		Query: query.val,
		Type:  siteType.val,
		Scope: scope.val,
		Limit: limit.val,
	}
	if _, err := iepnb.ValidateSearchRN2000Options(opts); err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.SearchRN2000(reqCtx, opts)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}
	if human {
		if err := renderSearchHuman(ctx, a.Stdout, res); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, res); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runENP(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("enp")
	query := &nonEmptyStringFlag{name: "query"}
	designation := &nonEmptyStringFlag{name: "designation"}
	scope := &nonEmptyStringFlag{name: "scope"}
	limit := &strictBase10IntFlag{name: "limit", val: iepnb.DefaultSearchLimit, min: 1, max: iepnb.MaxSearchLimit}
	var (
		human   bool
		timeout time.Duration
	)
	fs.Var(query, "query", "case-insensitive site name substring")
	fs.Var(designation, "designation", "case-insensitive protection designation substring (e.g. 'Parque Nacional')")
	fs.Var(scope, "scope", "scope: terrestre, marino, mixto (or terrestrial, marine, mixed)")
	fs.Var(limit, "limit", "maximum sites to return (1-200)")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--query": true, "-query": true,
		"--designation": true, "-designation": true,
		"--scope": true, "-scope": true,
		"--limit": true, "-limit": true,
		"--timeout": true, "-timeout": true,
	}
	numFlags := map[string]bool{"--limit": true, "-limit": true}
	pos, err := parseFlags(fs, args, boolFlags, valFlags, numFlags)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) > 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("enp does not accept positional arguments (got %q; use --query)", pos[0])})
	}
	opts := iepnb.SearchENPOptions{
		Query:       query.val,
		Designation: designation.val,
		Scope:       scope.val,
		Limit:       limit.val,
	}
	if _, err := iepnb.ValidateSearchENPOptions(opts); err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.SearchENP(reqCtx, opts)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}
	if human {
		if err := renderSearchHuman(ctx, a.Stdout, res); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, res); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runSite(ctx context.Context, args []string) int {
	humanHint := EffectiveHumanFlag(args)
	fs := newFlagSet("site")
	dataset := &nonEmptyStringFlag{name: "dataset"}
	var (
		human   bool
		timeout time.Duration
	)
	fs.Var(dataset, "dataset", "dataset to search: all (default), rn2000, or enp")
	fs.BoolVar(&human, "human", false, "human-readable output")
	fs.DurationVar(&timeout, "timeout", defaultCommandTimeout, "request timeout")

	boolFlags := map[string]bool{"--human": true, "-human": true}
	valFlags := map[string]bool{
		"--dataset": true, "-dataset": true,
		"--timeout": true, "-timeout": true,
	}
	pos, err := parseFlags(fs, args, boolFlags, valFlags, nil)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, humanHint, err)
	}
	if timeout <= 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "--timeout must be greater than 0"})
	}
	if len(pos) == 0 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: "site requires a site code argument (e.g. ES0000024 or ES702001)"})
	}
	if len(pos) > 1 {
		return writeErrorContext(ctx, a.Stderr, human, &iepnb.ValidationError{Message: fmt.Sprintf("site accepts exactly one site code argument (unexpected %q)", pos[1])})
	}
	opts := iepnb.SiteLookupOptions{
		Code:    pos[0],
		Dataset: dataset.val,
	}
	if _, err := iepnb.ValidateSiteLookupOptions(opts); err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.Client.GetSite(reqCtx, opts)
	if err != nil {
		return writeErrorContext(ctx, a.Stderr, human, err)
	}
	if human {
		if err := renderSiteLookupHuman(ctx, a.Stdout, res); err != nil {
			return writeErrorContext(ctx, a.Stderr, true, err)
		}
		return ExitOK
	}
	if err := writeJSON(ctx, a.Stdout, res); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func (a *App) runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 {
		return writeErrorContext(ctx, a.Stderr, EffectiveHumanFlag(args), &iepnb.ValidationError{Message: fmt.Sprintf("mcp does not accept arguments (got %q)", args[0])})
	}
	if a.RunMCP == nil {
		return writeErrorContext(ctx, a.Stderr, false, fmt.Errorf("MCP server runner is not configured"))
	}
	if err := a.RunMCP(ctx, a.Client, a.Stdin, a.Stdout); err != nil {
		return writeErrorContext(ctx, a.Stderr, false, err)
	}
	return ExitOK
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// EffectiveHumanFlag mirrors Go's flag bool parsing (strconv.ParseBool, respecting "--").
func EffectiveHumanFlag(args []string) bool {
	human := false
	for _, tok := range args {
		if tok == "--" {
			break
		}
		if tok == "--human" || tok == "-human" {
			human = true
			continue
		}
		if strings.HasPrefix(tok, "--human=") || strings.HasPrefix(tok, "-human=") {
			idx := strings.IndexByte(tok, '=')
			if v, err := strconv.ParseBool(tok[idx+1:]); err == nil {
				human = v
			}
		}
	}
	return human
}

func isSignedNumberLiteral(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	c := s[1]
	if !((c >= '0' && c <= '9') || c == '.') {
		return false
	}
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func canonicalFlagName(tok string) string {
	name := tok
	if idx := strings.IndexByte(name, '='); idx >= 0 {
		name = name[:idx]
	}
	name = strings.TrimPrefix(name, "--")
	name = strings.TrimPrefix(name, "-")
	return name
}

func parseFlags(fs *flag.FlagSet, args []string, boolFlags, valFlags, numFlags map[string]bool) ([]string, error) {
	var flagArgs []string
	var posArgs []string
	seenFlags := make(map[string]bool)

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			posArgs = append(posArgs, tok)
			continue
		}
		if tok == "-h" || tok == "--help" {
			return nil, &iepnb.ValidationError{Message: fmt.Sprintf("run 'natura2000 help %s' for command usage", fs.Name())}
		}
		if strings.Contains(tok, "=") {
			prefix := tok[:strings.IndexByte(tok, '=')]
			if !boolFlags[prefix] && !valFlags[prefix] {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("unknown flag %q", prefix)}
			}
			canon := canonicalFlagName(prefix)
			if seenFlags[canon] {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("flag --%s must not be specified more than once", canon)}
			}
			seenFlags[canon] = true
			flagArgs = append(flagArgs, tok)
			continue
		}
		if boolFlags[tok] {
			canon := canonicalFlagName(tok)
			if seenFlags[canon] {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("flag --%s must not be specified more than once", canon)}
			}
			seenFlags[canon] = true
			flagArgs = append(flagArgs, tok)
			continue
		}
		if valFlags[tok] {
			canon := canonicalFlagName(tok)
			if seenFlags[canon] {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("flag --%s must not be specified more than once", canon)}
			}
			seenFlags[canon] = true
			if i+1 >= len(args) {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("flag %s requires a value", tok)}
			}
			next := args[i+1]
			if next == "--" || (strings.HasPrefix(next, "-") && next != "-" && !(numFlags[tok] && isSignedNumberLiteral(next))) {
				return nil, &iepnb.ValidationError{Message: fmt.Sprintf("flag %s requires a value (got option %q; pass %s=%s for a literal leading dash)", tok, next, tok, next)}
			}
			flagArgs = append(flagArgs, tok, next)
			i++
			continue
		}
		return nil, &iepnb.ValidationError{Message: fmt.Sprintf("unknown flag %q", tok)}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return nil, &iepnb.ValidationError{Message: err.Error()}
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func writeUsageContext(ctx context.Context, w io.Writer) error {
	const usage = `natura2000 — Spain MITECO IEPNB Red Natura 2000, ENP, Forest, Drove Road & Wetland CLI + MCP server

Usage:
  natura2000 <command> [flags]

Commands:
  check --lat <y> --lon <x>                      Screen both RN2000 and ENP layers concurrently by WGS84 bbox
  rn2000 [--query <q>] [--type <t>] [--scope s]  Search Red Natura 2000 sites (RN2000:rn2000_2024, 1,862 sites)
  enp [--query <q>] [--designation <d>]          Search Espacios Naturales Protegidos (ENP:enp_2024, 1,934 areas)
  site <code> [--dataset <all|rn2000|enp>]       Look up an exact site code (e.g. ES0000024, ES702001)
  forests [--name <n>] [--province <p>] [--mup]  Search forest properties and the public-utility catalogue (MUP)
  vias [--province <p>] [--type <t>]             Search drove roads (vías pecuarias, RGVP)
  wetlands [--name <n>] [--region <r>]           Search the Spanish Wetland Inventory (IEZH)
  designations [--type <ramsar|mab|geopark>]     Search Ramsar sites, biosphere reserves, and geoparks
  inventory [--province <p>] [--species <s>]     Search Fourth National Forest Inventory plots (IFN4)
  layers                                         List supported MITECO IEPNB GeoServer WFS 2.0.0 layers
  mcp                                            Run read-only JSON-RPC 2.0 MCP server over stdio
  version                                        Print CLI version
  help [command]                                 Show general or per-command help

Common flags:
  --human                                        Terminal-safe human output (default: JSON for data/version commands)
  --timeout <duration>                           Request timeout (default: 25s)

Exit codes:
  0  Success (including verified 0-match point screening or search queries)
  1  Upstream, network, HTTP error, rate-limit (403/429), malformed/XML response, or stdout write error
  2  Invalid arguments, flags, CQL filters, coordinates, or invalid NATURA2000_BASE_URL
  3  Site code not found on verified empty lookup ('site'), or no forestry record has the --code
`
	return writeBytesContext(ctx, w, []byte(usage))
}

func commandHelpText(cmd string) (string, bool) {
	switch cmd {
	case "check":
		return "Usage: natura2000 check --lat <lat> --lon <lon> [--tolerance-m 10] [--limit 20] [--human] [--timeout 25s]\n" +
			"Concurrently screen Red Natura 2000 (RN2000:rn2000_2024) and Espacios Naturales Protegidos (ENP:enp_2024)\n" +
			"around a Spain WGS84 coordinate (lat [26, 45], lon [-20, 6]). Tolerance must be 1..5000 meters.\n" +
			"Note: WFS bbox screening checks bounding-box envelope overlap and is NOT a legal boundary certificate.\n", true
	case "rn2000":
		return "Usage: natura2000 rn2000 [--query <text>] [--type <A|B|C|zepa|lic|zec|both>] [--scope <terrestre|marino|mixto>] [--limit 20] [--human] [--timeout 25s]\n" +
			"Search Red Natura 2000 sites in Spain via MITECO IEPNB WFS 2.0.0 JSON (RN2000:rn2000_2024).\n" +
			"Wildcards (%, _, *) and SQL/CQL operators are rejected in --query.\n", true
	case "enp":
		return "Usage: natura2000 enp [--query <text>] [--designation <text>] [--scope <terrestre|marino|mixto>] [--limit 20] [--human] [--timeout 25s]\n" +
			"Search Espacios Naturales Protegidos in Spain via MITECO IEPNB WFS 2.0.0 JSON (ENP:enp_2024).\n" +
			"Examples: --designation 'Parque Nacional', --query 'Teide'. Wildcards and SQL/CQL operators are rejected.\n", true
	case "site":
		return "Usage: natura2000 site <code> [--dataset <all|rn2000|enp>] [--human] [--timeout 25s]\n" +
			"Look up a protected area by exact official code (id_ref / id_ref_es, e.g. ES0000024 for Doñana or ES702001 for El Teide).\n" +
			"Exits with code 3 (not_found) when GeoServer verifies 0 matches.\n", true
	case "layers":
		return "Usage: natura2000 layers [--human]\n" +
			"List the 2 verified protected-area layers and the 7 forestry layers (including IFN4 plots) of the\n" +
			"MITECO IEPNB GeoServer WFS 2.0.0 (CC-BY 4.0), with their coverage, without making network requests.\n", true
	case "mcp":
		return "Usage: natura2000 mcp\n" +
			"Run the strictly read-only JSON-RPC 2.0 MCP server over stdin/stdout.\n", true
	case "version":
		return "Usage: natura2000 version [--human]\n" +
			"Print the CLI version.\n", true
	case "help":
		return "Usage: natura2000 help [command]\n" +
			"Show general usage or detailed help for one command (check, rn2000, enp, site, forests, vias, wetlands,\n" +
			"designations, inventory, layers, mcp, version, help).\n", true
	default:
		text, ok := forestryHelp[cmd]
		return text, ok
	}
}
