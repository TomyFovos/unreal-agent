package analysis

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
)

func Encode(r Report, format string) ([]byte, error) {
	switch strings.ToLower(format) {
	case "bundle":
		return encodeBundle(r)
	case "csv", "research json":
		return encodeComparison(r, strings.EqualFold(format, "csv"))
	case "json":
		return json.Marshal(r, jsontext.WithIndent("  "))
	case "markdown":
		var b strings.Builder
		b.WriteString("# Session analysis\n\nMetadata and statistics only. JSON durations use nanoseconds.\n\n")
		for _, view := range exportViews {
			b.WriteString("## " + view + "\n\n")
			if view == "Context metrics" {
				writeContextMarkdown(&b, contextMeasurements(r))
				continue
			}
			for _, line := range Lines(r, view, true) {
				b.WriteString("- " + markdownText(line) + "\n")
			}
			b.WriteByte('\n')
		}
		return []byte(b.String()), nil
	default:
		return nil, errors.New("export format must be JSON, Markdown, Research JSON, CSV or Bundle")
	}
}

var markdownEscaper = strings.NewReplacer("\\", "\\\\", "`", "\\`", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "*", "\\*", "_", "\\_", "\n", " ", "\r", " ")

func markdownText(s string) string {
	return markdownEscaper.Replace(s)
}
