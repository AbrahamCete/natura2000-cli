package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

// cleanLine also removes the zero-width and filler runes that sanitizeText keeps.
func cleanLine(s string) string { return safe.SanitizeText(sanitizeText(s)) }

// writeForestryJSON also escapes zero-width and filler runes, which writeJSON leaves raw.
func writeForestryJSON(ctx context.Context, w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeBytesContext(ctx, w, safe.WireEscapeJSON(buf.Bytes()))
}

func writeForestryFooter(buf *bytes.Buffer, src forestry.Source) {
	fmt.Fprintf(buf, "Source: %s, %s (%s). Legal notice: %s\n", src.Attribution, src.License, src.LicenseURL, src.ReuseNoticeURL)
	if src.Transport == forestry.TransportLocalLoopbackOverride {
		fmt.Fprintln(buf, "Notice: NATURA2000_BASE_URL loopback override active. This data came from a local server, not from IEPNB.")
	}
}

// line joins "label: value" parts and skips the absent ones.
func line(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " | ")
}

func field(label, value string) string {
	if value == "" {
		return ""
	}
	return label + ": " + value
}

func number(label string, v *float64, unit string) string {
	if v == nil {
		return ""
	}
	return strings.TrimRight(label+": "+strconv.FormatFloat(*v, 'f', -1, 64)+" "+unit, " ")
}

func count(label string, v *int) string {
	if v == nil {
		return ""
	}
	return label + ": " + strconv.Itoa(*v)
}

func flagField(label string, v *bool) string {
	if v == nil {
		return ""
	}
	if *v {
		return label + ": yes"
	}
	return label + ": no"
}

func title(name, code string) string {
	if name == "" {
		name = "(no name)"
	}
	if code != "" {
		return name + " [" + code + "]"
	}
	return name
}

func forestLines(f forestry.Forest) []string {
	code := f.Code
	if code == "" {
		code = f.PropertyID
	}
	return []string{
		title(f.Name, code),
		line(field("province", strings.Join(f.Provinces, ", ")), field("owner", f.Owner), field("ownership", f.OwnershipClass)),
		line(field("status", f.LegalStatus), count("catalogue number", f.CatalogueNumber), number("catalogue area", f.CatalogueAreaHa, "ha"), number("mapped area", f.MappedAreaHa, "ha")),
		line(field("declared", f.DeclaredOn), flagField("demarcated", f.Demarcated), flagField("boundary marked", f.BoundaryMarked), flagField("certified", f.Certified), field("scheme", f.CertificationScheme)),
	}
}

func viaLines(v forestry.Via) []string {
	return []string{
		title(v.Name, v.Code),
		line(field("type", v.Type), field("status", v.Status), number("length", v.LengthM, "m"), field("national network", v.NationalNetwork)),
		line(field("municipality", v.MunicipalityCode), field("province", v.Province), field("classified on", v.ClassifiedOn)),
		field("notes", v.Notes),
	}
}

func wetlandLines(w forestry.Wetland) []string {
	return []string{
		title(w.Name, w.Code),
		line(number("area", w.AreaHa, "ha"), field("region", w.Region)),
		line(field("subunit", w.SubunitCode), field("subunit name", w.SubunitName), number("subunit area", w.SubunitAreaHa, "ha")),
	}
}

func designationLines(d forestry.Designation) []string {
	return []string{
		title(d.Name, d.Code),
		line(field("type", d.Type), count("designated", d.DesignatedYear), number("official area", d.OfficialAreaHa, "ha"), flagField("withdrawn", d.Withdrawn)),
		line(field("regions", strings.Join(d.Regions, ", ")), field("scope", d.Scope)),
	}
}

func plotLines(p forestry.Plot) []string {
	var species []string
	for _, s := range p.Species {
		species = append(species, s.Code)
	}
	return []string{
		"Plot " + title(p.Province, p.Code),
		line(field("municipality", p.MunicipalityCode), number("lat", p.Lat, ""), number("lon", p.Lon, ""), field("species codes", strings.Join(species, ", "))),
		line(count("canopy cover %", p.CanopyCoverPct), number("trees", p.TreesPerHa, "per ha"), number("basal area", p.BasalAreaM2Ha, "m2/ha")),
		line(number("volume over bark", p.VolumeOverBarkM3Ha, "m3/ha"), number("biomass", p.BiomassTHa, "t/ha"), number("carbon", p.CarbonTHa, "t/ha")),
	}
}

func renderResultHuman[T any](ctx context.Context, w io.Writer, res *forestry.Result[T], lines func(T) []string) error {
	var buf bytes.Buffer
	matched := "unknown"
	if res.NumberMatched != nil {
		matched = strconv.Itoa(*res.NumberMatched)
	}
	fmt.Fprintf(&buf, "%s: %d shown, %s matched (offset %d)\n", res.Dataset, res.NumberReturned, matched, res.Offset)
	for i, rec := range res.Records {
		for j, text := range lines(rec) {
			text = cleanLine(text)
			switch {
			case j == 0:
				fmt.Fprintf(&buf, "%d. %s\n", res.Offset+i+1, text)
			case text != "":
				fmt.Fprintf(&buf, "   %s\n", text)
			}
		}
	}
	if res.NextOffset != nil {
		fmt.Fprintf(&buf, "More records exist. Next page: --offset %d\n", *res.NextOffset)
	}
	if res.Near != nil {
		fmt.Fprintf(&buf, "Note: %s\n", res.Near.Note)
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", cleanLine(warning))
	}
	writeForestryFooter(&buf, res.Source)
	return writeBytesContext(ctx, w, buf.Bytes())
}

func writeForestryLayers(buf *bytes.Buffer, c *forestry.LayerCatalog) {
	fmt.Fprintf(buf, "\nForestry, wetland, and designation layers (%d, observed on %s)\n", len(c.Layers), c.ObservedOn)
	for _, l := range c.Layers {
		fmt.Fprintf(buf, "%s (natura2000 %s)\n   %s\n   %d records. %s\n", l.WFSLayer, l.Command, l.Description, l.RecordsObserved, l.Coverage)
	}
	fmt.Fprintf(buf, "Note: %s\n", c.Note)
}
