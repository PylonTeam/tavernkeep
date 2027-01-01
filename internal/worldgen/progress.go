package worldgen

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Terraria's dedicated menu prints the same weighted overall progress,
// message and current pass value used by UIWorldLoad. Both values are 0–100.
type Progress struct {
	Message        string   `json:"message"`
	Overall        float64  `json:"overall"`
	Current        float64  `json:"current"`
	Evil           string   `json:"evil"`
	Passes         []string `json:"passes,omitempty"`
	PassNumber     int      `json:"passNumber,omitempty"`   // 1-based position, including repeated names.
	PassRangeEnd   int      `json:"passRangeEnd,omitempty"` // Inclusive end of a vanilla estimate.
	PassesComplete bool     `json:"passesComplete,omitempty"`
	Preview        *Preview `json:"preview,omitempty"`
}

// Menu samples may be rounded or arrive just after the next pass starts.
// Retain the pass identity and the highest weighted overall value observed.
func (p *Progress) sample(line string) bool {
	next, ok := progressLine(line, p.Evil)
	if !ok || p.PassesComplete {
		return false
	}
	p.Message, p.Current = next.Message, next.Current
	p.Overall = max(p.Overall, next.Overall)
	return true
}

func (p *Progress) finish(message string) {
	p.Message, p.Overall, p.Current = message, 100, 100
	p.PassRangeEnd = 0
	p.PassesComplete = len(p.Passes) != 0
}

var passStart = regexp.MustCompile(`^PYLON_PASS ([1-9][0-9]*) ([0-9]+(?:\.[0-9]+)?(?:[Ee][+-]?[0-9]+)?)$`)

// AtlasGen announces the ordered list once. Treat it as immutable so earlier
// snapshots can be read concurrently while later passes run.
func (p *Progress) telemetry(line string) bool {
	if data, ok := strings.CutPrefix(line, "PYLON_PASSES "); ok {
		var names []string
		if len(p.Passes) != 0 || len(data) > 32<<10 || !utf8.ValidString(data) ||
			json.Unmarshal([]byte(data), &names) != nil || len(names) == 0 || len(names) > 512 {
			return false
		}
		for _, name := range names {
			if name == "" || !validText(name, 128) || strings.ContainsRune(name, utf8.RuneError) {
				return false
			}
		}
		p.Passes = names
		return true
	}
	if len(p.Passes) == 0 || p.PassesComplete {
		return false
	}
	if line == "PYLON_DONE" {
		p.finish("Saving world…")
		return true
	}
	fields := passStart.FindStringSubmatch(line)
	if fields == nil {
		return false
	}
	number, err := strconv.Atoi(fields[1])
	if err != nil || number <= p.PassNumber || number > len(p.Passes) {
		return false
	}
	overall, err := strconv.ParseFloat(fields[2], 64)
	if err != nil || overall > 100 {
		return false
	}
	p.PassNumber, p.Message, p.Current = number, p.Passes[number-1], 0
	p.Overall = max(p.Overall, overall)
	return true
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
