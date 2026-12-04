package completions

import "strings"

// Only the last detail can change. Keep its growing field separate from the
// wire map until the detail closes, and avoid rebuilding the display prefix.
type reasoningDetails struct {
	wire      []chatReasoningDetail
	prefix    strings.Builder
	field     string
	fragments strings.Builder
}

func (d *reasoningDetails) tailText() (key, text string) {
	if len(d.wire) == 0 {
		return "", ""
	}
	tail := d.wire[len(d.wire)-1]
	for _, key := range [...]string{"text", "summary"} {
		if key == d.field {
			return key, d.fragments.String()
		}
		if text, ok := tail[key].(string); ok {
			return key, text
		}
	}
	return "", ""
}

func (d *reasoningDetails) display() string {
	_, tail := d.tailText()
	return d.prefix.String() + tail
}

func (d *reasoningDetails) flushTail() {
	if d.field != "" {
		d.wire[len(d.wire)-1][d.field] = d.fragments.String()
		d.field = ""
		d.fragments.Reset()
	}
}

// Adjacent text/summary details merge by type, irrespective of any index.
// Opaque/encrypted details retain their individual wire order.
func (d *reasoningDetails) append(delta []chatReasoningDetail) string {
	if len(delta) == 0 {
		return ""
	}
	_, previous := d.tailText()
	prefixLen, count := d.prefix.Len(), len(d.wire)
	replaced := false
	for _, detail := range delta {
		kind, _ := detail["type"].(string)
		field := ""
		switch kind {
		case "reasoning.text":
			field = "text"
		case "reasoning.summary":
			field = "summary"
		}
		if field != "" && len(d.wire) != 0 && d.wire[len(d.wire)-1]["type"] == kind {
			changed := d.merge(detail, field)
			replaced = replaced || changed && len(d.wire) == count
			continue
		}
		_, tail := d.tailText()
		d.prefix.WriteString(tail)
		d.flushTail()
		owned := make(chatReasoningDetail, len(detail))
		for key, value := range detail {
			owned[key] = value
		}
		d.wire = append(d.wire, owned)
	}
	closed := d.prefix.String()[prefixLen:]
	_, tail := d.tailText()
	if len(previous) <= len(closed) {
		if replaced && !strings.HasPrefix(closed, previous) {
			return ""
		}
		return closed[len(previous):] + tail
	}
	if replaced && (!strings.HasPrefix(previous, closed) || !strings.HasPrefix(tail, previous[len(closed):])) {
		return ""
	}
	return tail[len(previous)-len(closed):]
}

func (d *reasoningDetails) merge(detail chatReasoningDetail, field string) (replaced bool) {
	displayKey, _ := d.tailText()
	tail := d.wire[len(d.wire)-1]
	for key, value := range detail {
		piece, isString := value.(string)
		switch {
		case key == field && isString:
			if d.field == "" {
				previous, _ := tail[key].(string)
				d.fragments.WriteString(previous)
				d.field = key
			}
			d.fragments.WriteString(piece)
		case isString && piece == "":
			if _, exists := tail[key]; !exists {
				tail[key] = value
			}
		default:
			if key == d.field {
				d.field = ""
				d.fragments.Reset()
			}
			tail[key] = value
			replaced = replaced || key == displayKey
		}
	}
	key, _ := d.tailText()
	return replaced || key != displayKey
}
