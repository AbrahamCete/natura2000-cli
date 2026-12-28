package forestry

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

// allowedTextPunct lists the punctuation accepted in free-text filters. LIKE wildcards
// (% _ *), backslashes, and CQL operators are absent, so user text only ever matches literally.
const allowedTextPunct = " -'’`´.,/:()&+·\"“”«»"

// cleanText validates a free-text filter and returns it trimmed with single spaces.
func cleanText(raw, field string) (string, error) {
	if safe.HasInvalidInput(raw) {
		return "", &ValidationError{Message: field + " contains invalid UTF-8, control, or invisible characters"}
	}
	text := strings.Join(strings.Fields(raw), " ")
	if text == "" {
		return "", &ValidationError{Message: field + " must not be empty"}
	}
	if strings.Contains(text, "--") {
		return "", &ValidationError{Message: field + " contains a forbidden comment sequence"}
	}
	count, meaningful := 0, false
	for _, r := range text {
		count++
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			meaningful = true
		case unicode.Is(unicode.Mn, r):
		case !strings.ContainsRune(allowedTextPunct, r):
			return "", &ValidationError{Message: fmt.Sprintf("%s contains the forbidden character %q (wildcards and operators are not allowed)", field, r)}
		}
	}
	if count > MaxTextRunes {
		return "", &ValidationError{Message: fmt.Sprintf("%s must not exceed %d characters", field, MaxTextRunes)}
	}
	if !meaningful {
		return "", &ValidationError{Message: field + " must contain at least one letter or digit"}
	}
	return text, nil
}

// cleanCode validates an exact record code.
func cleanCode(raw string) (string, error) {
	if raw == "" || len(raw) > MaxCodeBytes {
		return "", &ValidationError{Message: fmt.Sprintf("code must have between 1 and %d characters", MaxCodeBytes)}
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		alnum := isDigit(c) || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !alnum && (i == 0 || (c != '-' && c != '_' && c != '.')) {
			return "", &ValidationError{Message: "code may contain only ASCII letters, digits, '-', '_', and '.'"}
		}
	}
	return raw, nil
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return s != ""
}

// cleanMunicipality accepts a five-digit INE municipality code, or four digits when the
// leading zero of the province was dropped, and returns the five-digit form. Prefix 53 is not
// a province: upstream uses it for some records in Burgos, Segovia, and other provinces.
func cleanMunicipality(raw string) (string, error) {
	invalid := &ValidationError{Message: "municipality must be a five-digit INE code such as 47186"}
	if !allDigits(raw) || len(raw) < 4 || len(raw) > 5 {
		return "", invalid
	}
	code := padCode(raw, 5)
	if prov := code[:2]; prov < "01" || prov > "53" {
		return "", invalid
	}
	return code, nil
}

// cleanSpecies accepts an IFN tree species code of up to three digits, zero-padded as upstream.
func cleanSpecies(raw string) (string, error) {
	if !allDigits(raw) || len(raw) > 3 || strings.Trim(raw, "0") == "" {
		return "", &ValidationError{Message: "species must be a numeric IFN species code from 1 to 999, such as 21"}
	}
	return padCode(raw, 3), nil
}

func padCode(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return strings.Repeat("0", width-len(s)) + s
}

// choice is one accepted value of a closed filter.
type choice struct {
	key   string // documented input
	value string // exact upstream value
}

var ownershipChoices = []choice{
	{"public", "Montes Públicos"},
	{"private", "Montes Privados"},
}

var viaTypeChoices = []choice{
	{"canada", "Cañada"},
	{"cordel", "Cordel"},
	{"vereda", "Vereda"},
	{"colada", "Colada"},
	{"associated-place", "Lugares asociados (abrevaderos, descansadero…)"},
	{"other", "Otras vías de menor entidad"},
}

var viaStatusChoices = []choice{
	{"classified", "Clasificada"},
	{"unclassified", "No clasificada"},
	{"demarcated", "Deslindada"},
	{"marked", "Amojonada"},
	{"not-harmonized", "Información no armonizada"},
}

func choiceKeys(choices []choice) []string {
	keys := make([]string, len(choices))
	for i, c := range choices {
		keys[i] = c.key
	}
	return keys
}

// Documented inputs of the closed filters, in display order.
func OwnershipValues() []string       { return choiceKeys(ownershipChoices) }
func ViaTypeValues() []string         { return choiceKeys(viaTypeChoices) }
func ViaStatusValues() []string       { return choiceKeys(viaStatusChoices) }
func DesignationTypeValues() []string { return []string{"ramsar", "mab", "geopark"} }

// pick matches input against a documented key or the upstream value, ignoring case and accents.
func pick(raw, field string, choices []choice) (choice, error) {
	if !safe.HasInvalidInput(raw) {
		in := foldName(raw)
		for _, c := range choices {
			if in == c.key || in == foldName(c.value) {
				return c, nil
			}
		}
	}
	return choice{}, &ValidationError{Message: fmt.Sprintf("invalid %s %s (use one of: %s)", field, safe.QuoteInput(raw), strings.Join(choiceKeys(choices), ", "))}
}

func (p Page) validated() (Page, error) {
	if p.Limit == 0 {
		p.Limit = DefaultLimit
	}
	if p.Limit < 1 || p.Limit > MaxLimit {
		return p, &ValidationError{Message: fmt.Sprintf("limit must be between 1 and %d", MaxLimit)}
	}
	if p.Offset < 0 || p.Offset > MaxOffset {
		return p, &ValidationError{Message: fmt.Sprintf("offset must be between 0 and %d", MaxOffset)}
	}
	if p.Code != "" {
		if _, err := cleanCode(p.Code); err != nil {
			return p, err
		}
	}
	if p.Near != nil {
		if err := validateNear(p.Near); err != nil {
			return p, err
		}
	}
	return p, nil
}
