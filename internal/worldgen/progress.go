package worldgen

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Terraria's dedicated menu prints the same weighted overall progress,
// message and current pass value used by UIWorldLoad. Both values are 0–100.
type Progress struct {
	Message string  `json:"message"`
	Overall float64 `json:"overall"`
	Current float64 `json:"current"`
	Evil    string  `json:"evil"`
}

func percent(text string) (float64, bool) {
	n, ok := strings.CutSuffix(text, "%")
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseFloat(strings.Replace(strings.TrimSpace(n), ",", ".", 1), 64)
	return value, err == nil && value >= 0 && value <= 100
}

func progressLine(line, evil string) (Progress, bool) {
	first, rest, ok := strings.Cut(line, " - ")
	end := strings.LastIndex(rest, " - ")
	if !ok || end < 1 {
		return Progress{}, false
	}
	message := strings.TrimSpace(rest[:end])
	overall, valid := percent(first)
	current, ok := percent(rest[end+3:])
	if !valid || !ok || message == "" || len(message) > 512 || !utf8.ValidString(message) || strings.IndexFunc(message, unicode.IsControl) >= 0 {
		return Progress{}, false
	}
	return Progress{Message: message, Overall: overall, Current: current, Evil: evil}, true
}
