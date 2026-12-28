package forestry

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"html"
	"regexp"
	"strings"

	"github.com/AbrahamCete/natura2000-cli/internal/safe"
)

const (
	maxExceptionBodyBytes = 64 << 10
	maxExceptionTextBytes = 240
)

// parserEcho matches the parts of a GeoServer CQL error that repeat the submitted filter or
// list grammar tokens.
var parserEcho = regexp.MustCompile(`(?is)\s*(?:was expecting one of|parsing\s*:|encountered\s).*`)

// Java diagnostics that GeoServer copies into its messages. Stack frames run to the end.
var (
	stackFrames    = regexp.MustCompile(`(?s)\bat [\w.$<>/]+\(.*`)
	exceptionClass = regexp.MustCompile(`\b(?:java|javax|org|net|com)\.[\w.$]+(?:Exception|Error)\b:?\s*`)
	databaseUser   = regexp.MustCompile(`(?i)\b([\w.\-]*user(?:name)?)(?:\s*(?:=|%3d)\s*(?:"[^"]*"|'[^']*'|[^\s"',;&]+)|\s+"[^"]*")`)
)

// owsException extracts a redacted message from an OWS ExceptionReport in XML or JSON.
// GeoServer can return either with HTTP 200, so callers check successful bodies too.
func owsException(body []byte) (string, bool) {
	if len(body) > maxExceptionBodyBytes {
		body = body[:maxExceptionBodyBytes]
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return "", false
	}
	switch trimmed[0] {
	case '<':
		return xmlException(trimmed)
	case '{':
		return jsonException(trimmed)
	}
	return "", false
}

func xmlException(body []byte) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	found := false
	var texts []string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "ExceptionReport", "ServiceExceptionReport":
			found = true
		case "ExceptionText", "ServiceException":
			var text string
			if dec.DecodeElement(&text, &start) == nil {
				texts = append(texts, text)
			}
		}
	}
	if !found {
		return "", false
	}
	return cleanException(texts), true
}

func jsonException(body []byte) (string, bool) {
	var report struct {
		Exceptions []struct {
			Text string `json:"text"`
		} `json:"exceptions"`
	}
	if json.Unmarshal(body, &report) != nil || report.Exceptions == nil {
		return "", false
	}
	var texts []string
	for _, e := range report.Exceptions {
		texts = append(texts, e.Text)
	}
	return cleanException(texts), true
}

func cleanException(texts []string) string {
	var parts []string
	for _, t := range texts {
		// Remove hidden runes first, so they cannot split a marker the patterns look for.
		// GeoServer escapes entities twice in XML.
		t = safe.SanitizeText(html.UnescapeString(safe.SanitizeText(t)))
		t = parserEcho.ReplaceAllString(t, "")
		t = stackFrames.ReplaceAllString(t, "")
		t = exceptionClass.ReplaceAllString(t, "")
		t = strings.TrimSpace(databaseUser.ReplaceAllString(t, "$1=[REDACTED]"))
		if t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return "no details provided"
	}
	return safe.BoundRedacted(strings.Join(parts, "; "), maxExceptionTextBytes)
}
