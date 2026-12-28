package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/AbrahamCete/natura2000-cli/internal/forestry"
	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

// sanitizeText removes ANSI escape sequences (7-bit ESC CSI/OSC and 8-bit C1 CSI/OSC),
// ASCII/C1 control chars, Unicode BiDi overrides/isolates/marks, and Unicode line/paragraph separators.
func sanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 < len(runes) {
				next := runes[i+1]
				if next == '[' {
					i += 2
					for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
						i++
					}
					continue
				}
				if next == ']' {
					i += 2
					for i < len(runes) {
						if runes[i] == 0x07 || runes[i] == 0x9c {
							break
						}
						if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
							i++
							break
						}
						i++
					}
					continue
				}
				i++
			}
			continue
		}
		if r == 0x9b {
			i++
			for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
				i++
			}
			continue
		}
		if r == 0x9d {
			i++
			for i < len(runes) {
				if runes[i] == 0x9c || runes[i] == 0x07 {
					break
				}
				if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
					i++
					break
				}
				i++
			}
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x2069) ||
			r == 0x2028 || r == 0x2029 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func writeBytesContext(ctx context.Context, w io.Writer, data []byte) error {
	if ctx == nil || ctx.Done() == nil {
		_, err := w.Write(data)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.Write(data)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func writeJSON(ctx context.Context, w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return writeBytesContext(ctx, w, escapeJSONDisplayControls(buf.Bytes()))
}

func fallbackDash(s string) string {
	c := sanitizeText(strings.TrimSpace(s))
	if c == "" {
		return "-"
	}
	return c
}

func formatOptInt(v *int) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d", *v)
}

func formatOptAreaHA(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f ha", *v)
}

func formatLayerTriState(v *bool) string {
	if v == nil {
		return "unknown"
	}
	if *v {
		return "YES"
	}
	return "no"
}

func formatTriStateBool(v *bool) string {
	if v == nil {
		return "unknown (incomplete/truncated; check matched layers and warnings)"
	}
	if *v {
		return "YES (bbox overlap found)"
	}
	return "NO (0 bbox matches across both RN2000 and ENP layers)"
}

func writeSourceFooterHuman(buf *bytes.Buffer, src iepnb.SourceInfo) {
	fmt.Fprintln(buf)
	if src.LocalTestOverride {
		fmt.Fprintln(buf, "Notice:  LOCAL TEST DATA (NATURA2000_BASE_URL loopback override; not live MITECO IEPNB)")
	}
	fmt.Fprintf(buf, "Source:  %s (%s) — %s\n", sanitizeText(src.Name), sanitizeText(src.URL), sanitizeText(src.Service))
	if src.LicenseURL != "" {
		fmt.Fprintf(buf, "License: %s (%s)\n", sanitizeText(src.License), sanitizeText(src.LicenseURL))
	} else {
		fmt.Fprintf(buf, "License: %s\n", sanitizeText(src.License))
	}
	if src.ReuseNoticeURL != "" {
		fmt.Fprintf(buf, "Reuse:   %s\n", sanitizeText(src.ReuseNoticeURL))
	}
}

func renderLayersHuman(ctx context.Context, w io.Writer, res *forestry.Catalog) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "MITECO IEPNB GeoServer WFS 2.0.0 Layers (%d)\n", res.Count)
	fmt.Fprintf(&buf, "%-8s  %-20s  %-24s  %6s  %s\n", "KEY", "WFS LAYER", "ENDPOINT", "SITES", "DESCRIPTION")
	for _, l := range res.Layers {
		fmt.Fprintf(&buf, "%-8s  %-20s  %-24s  %6d  %s\n",
			sanitizeText(l.Key),
			sanitizeText(l.WFSLayer),
			sanitizeText(l.EndpointPath),
			l.ReferenceCount,
			sanitizeText(l.Description),
		)
	}
	writeForestryLayers(&buf, res.Forestry)
	writeSourceFooterHuman(&buf, res.Source)
	return writeBytesContext(ctx, w, buf.Bytes())
}

func renderCheckPointHuman(ctx context.Context, w io.Writer, res *iepnb.CheckPointResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Protected Area BBox Screening — (%.6f, %.6f) +/- %dm\n", res.QueryLat, res.QueryLon, res.ToleranceM)
	fmt.Fprintf(&buf, "Protected BBox Matches: %s\n", formatTriStateBool(res.HasProtectedMatches))
	if len(res.MatchedLayers) > 0 {
		fmt.Fprintf(&buf, "Matched Layers:         %s\n", sanitizeText(strings.Join(res.MatchedLayers, ", ")))
	}
	if len(res.TruncatedLayers) > 0 {
		fmt.Fprintf(&buf, "Truncated Layers:       %s\n", sanitizeText(strings.Join(res.TruncatedLayers, ", ")))
	}
	fmt.Fprintf(&buf, "Retrieved:              %s\n", sanitizeText(res.RetrievedAt))
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning:                %s\n", sanitizeText(warn))
	}
	fmt.Fprintln(&buf)
	fmt.Fprintf(&buf, "%-8s  %-18s  %-7s  %8s  %8s  %s\n", "LAYER", "WFS LAYER", "MATCHED", "TOTAL", "SHOWN", "SAMPLE SITE")
	for _, l := range res.Layers {
		sample := "-"
		if len(l.Matches) > 0 {
			m := l.Matches[0]
			label := fallbackDash(m.Name)
			code := fallbackDash(m.SiteCode)
			if code != "-" {
				sample = fmt.Sprintf("%s (%s)", label, code)
			} else {
				sample = label
			}
		}
		fmt.Fprintf(&buf, "%-8s  %-18s  %-7s  %8s  %8d  %s\n",
			sanitizeText(l.Key),
			sanitizeText(l.WFSLayer),
			formatLayerTriState(l.InProtectedBBoxMatches),
			formatOptInt(l.NumberMatched),
			l.Shown,
			truncate(sample, 48),
		)
	}
	fmt.Fprintf(&buf, "\nDisclaimer: %s\n", sanitizeText(res.Disclaimer))
	writeSourceFooterHuman(&buf, res.Source)
	return writeBytesContext(ctx, w, buf.Bytes())
}

func renderSearchHuman(ctx context.Context, w io.Writer, res *iepnb.SearchResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "IEPNB %s (%s) — matched: %s | shown: %d\n",
		strings.ToUpper(sanitizeText(res.Dataset)), sanitizeText(res.WFSLayer), formatOptInt(res.NumberMatched), res.Shown)
	if len(res.Filters) > 0 {
		keys := make([]string, 0, len(res.Filters))
		for k := range res.Filters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", sanitizeText(k), sanitizeText(res.Filters[k])))
		}
		fmt.Fprintf(&buf, "Filters:   %s\n", strings.Join(parts, ", "))
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning:   %s\n", sanitizeText(warn))
	}
	if len(res.Sites) == 0 {
		if res.NumberMatched == nil {
			fmt.Fprintln(&buf, "No sites were returned, and WFS did not report a verified match count.")
		} else if *res.NumberMatched > 0 || res.Truncated {
			fmt.Fprintf(&buf, "No sites were returned in this page, but WFS indicates matches exist or pagination continues (matched: %d).\n", *res.NumberMatched)
		} else {
			fmt.Fprintln(&buf, "No protected sites matched the requested filters.")
		}
	} else {
		fmt.Fprintln(&buf)
		fmt.Fprintf(&buf, "%-12s  %-32s  %-22s  %-18s  %s\n", "CODE", "NAME", "DESIGNATION", "SCOPE", "AREA")
		for _, s := range res.Sites {
			fmt.Fprintf(&buf, "%-12s  %-32s  %-22s  %-18s  %s\n",
				truncate(fallbackDash(s.SiteCode), 12),
				truncate(fallbackDash(s.Name), 32),
				truncate(fallbackDash(s.Designation), 22),
				truncate(fallbackDash(s.Scope), 18),
				formatOptAreaHA(s.AreaHA),
			)
		}
	}
	writeSourceFooterHuman(&buf, res.Source)
	return writeBytesContext(ctx, w, buf.Bytes())
}

func renderSiteLookupHuman(ctx context.Context, w io.Writer, res *iepnb.SiteLookupResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Site Lookup %s (dataset: %s) — %d match(es)\n",
		sanitizeText(res.Code), sanitizeText(res.Dataset), res.Count)
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", sanitizeText(warn))
	}
	for _, s := range res.Matches {
		fmt.Fprintln(&buf)
		fmt.Fprintf(&buf, "Dataset:      %s (%s)\n", sanitizeText(s.Dataset), sanitizeText(s.WFSLayer))
		fmt.Fprintf(&buf, "Code:         %s (id_ref=%s, id_ref_es=%s)\n", fallbackDash(s.SiteCode), fallbackDash(s.IDRef), fallbackDash(s.IDRefES))
		fmt.Fprintf(&buf, "Name:         %s\n", fallbackDash(s.Name))
		fmt.Fprintf(&buf, "Designation:  %s\n", fallbackDash(s.Designation))
		fmt.Fprintf(&buf, "Scope:        %s\n", fallbackDash(s.Scope))
		fmt.Fprintf(&buf, "Authority:    %s\n", fallbackDash(s.ManagingAuthority))
		fmt.Fprintf(&buf, "Area:         %s\n", formatOptAreaHA(s.AreaHA))
		if s.DesignatedYear != nil {
			fmt.Fprintf(&buf, "Designated:   %d\n", *s.DesignatedYear)
		}
		if s.IUCNCategory != "" {
			fmt.Fprintf(&buf, "IUCN:         %s\n", sanitizeText(s.IUCNCategory))
		}
		if s.Description != "" {
			fmt.Fprintf(&buf, "Description:  %s\n", truncate(sanitizeText(s.Description), 240))
		}
	}
	writeSourceFooterHuman(&buf, res.Source)
	return writeBytesContext(ctx, w, buf.Bytes())
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}
