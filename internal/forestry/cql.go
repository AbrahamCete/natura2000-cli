package forestry

import (
	"fmt"
	"strings"
)

// Every CQL fragment is built here from fixed attribute names and validated values.

func cqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func cqlEquals(attr, value string) string { return attr + "=" + cqlQuote(value) }

// cqlContains matches text ignoring case, accents, and runs of whitespace. Upstream names are
// written with and without accents, and some hold double spaces or line breaks; ILIKE never
// matches a value with a line break. Without this folding, searches would report false zeros.
func cqlContains(attr, text string) string {
	folded := strings.Join(strings.Fields(stripAccents(text)), " ")
	return fmt.Sprintf(`strReplace(strStripAccents(%s),'\s+',' ',true) ILIKE %s`, attr, cqlQuote("%"+folded+"%"))
}

func cqlAny(terms ...string) string {
	if len(terms) == 1 {
		return terms[0]
	}
	return "(" + strings.Join(terms, " OR ") + ")"
}

// cqlListHas matches one exact item of a comma-separated list attribute.
func cqlListHas(attr, item string) string {
	return cqlAny(
		cqlEquals(attr, item),
		attr+" LIKE "+cqlQuote(item+",%"),
		attr+" LIKE "+cqlQuote("%,"+item),
		attr+" LIKE "+cqlQuote("%,"+item+",%"),
	)
}

func cqlBBox(n Near) string {
	b := boundingBox(n)
	return fmt.Sprintf("BBOX(geom,%s,%s,%s,%s,'CRS:84')", formatE7(b[0]), formatE7(b[1]), formatE7(b[2]), formatE7(b[3]))
}
