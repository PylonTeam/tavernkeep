package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"

	"resin/tavernkeep/internal/gamehost"
)

type probe struct {
	players, world string
	checkedAt      time.Time
}

func (p probe) fresh(now time.Time) bool {
	age := now.Sub(p.checkedAt)
	return age >= 0 && age < 30*time.Second
}

// The website's cached probe is supplemental. Missing or stale counts must
// never imply zero players or authorize disruptive actions.
func websiteStatus(ctx context.Context) map[server]probe {
	client := http.Client{Timeout: 1500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8080/servers/v1", nil)
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	return readProbes(res.Body, time.Now())
}

func readProbes(r io.Reader, now time.Time) map[server]probe {
	var data struct {
		Servers []struct {
			ID                string
			Port              int
			Players, Capacity *int
			State, WorldName  string
			Stale             bool
			CheckedAt         time.Time
		}
	}
	if json.NewDecoder(io.LimitReader(r, 2<<20)).Decode(&data) != nil {
		return nil
	}
	rows := map[server]probe{}
	for _, row := range data.Servers {
		p := probe{players: "-", world: strings.TrimSpace(clean(row.WorldName)), checkedAt: row.CheckedAt}
		if row.Stale || !p.fresh(now) {
			continue
		}
		s := server{row.ID, row.Port}
		switch row.State {
		case "full":
			p.players = "full"
		case "online":
			if row.Players != nil && row.Capacity != nil {
				p.players = fmt.Sprintf("%d/%d", *row.Players, *row.Capacity)
			}
		default:
			continue
		}
		rows[s] = p
	}
	return rows
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

func selected(st gamehost.Status) string {
	if st.Selected == "" {
		return "-"
	}
	for _, w := range st.Worlds {
		if w.ID == st.Selected {
			return clean(w.Name)
		}
	}
	return "(missing)"
}

func (a app) state(state string) string {
	label := clean(state)
	if !a.color {
		return label
	}
	code := "33"
	switch state {
	case "running":
		code = "32"
	case "stopped":
		code = "90"
	case "crashed", "unavailable":
		code = "31"
	}
	return "\033[" + code + "m" + label + "\033[0m"
}

func stage(st gamehost.Status) string {
	if g := st.Generation; g != nil {
		return fmt.Sprintf("%.1f%% %s", g.Overall, clean(g.Message))
	}
	return clean(st.Stage)
}

func plainTable() table.Writer {
	t := table.NewWriter()
	t.Style().Options = table.Options{}
	t.Style().Box.PaddingLeft = ""
	t.Style().Box.PaddingRight = "  "
	t.SuppressTrailingSpaces()
	return t
}

func (a app) renderStatus(rows []table.Row) string {
	return a.renderTable(table.Row{"Server", "State", "Port", "Players", "Uptime", "World"}, rows)
}

func (a app) renderTable(header table.Row, rows []table.Row) string {
	t := plainTable()
	if a.width > 0 {
		t.SetStyle(table.StyleRounded)
		t.Style().Format.Header = text.FormatDefault
	}
	t.AppendHeader(header)
	t.AppendRows(rows)
	output := t.Render()
	first, _, _ := strings.Cut(output, "\n")
	if a.width == 0 || text.StringWidthWithoutEscSequences(first) <= a.width {
		return output
	}
	return a.stackFields(header, rows)
}

// Keep long values readable on narrow terminals and preserve the plain
// key/value format for redirected single-server details.
func (a app) stackFields(header table.Row, rows []table.Row) string {
	stack := plainTable()
	if a.width > 0 {
		labelWidth := 0
		for _, label := range header {
			labelWidth = max(labelWidth, text.StringWidthWithoutEscSequences(label.(string)))
		}
		stack.SetColumnConfigs([]table.ColumnConfig{{Number: 2, WidthMax: max(1, a.width-labelWidth-2)}})
	}
	for i, row := range rows {
		if i > 0 {
			stack.AppendRow(table.Row{"", ""})
		}
		for j, key := range header {
			stack.AppendRow(table.Row{key, row[j]})
		}
	}
	return stack.Render()
}

func (a app) status(ctx context.Context, list []server, probes map[server]probe, detail bool) error {
	var rows []table.Row
	var labels, details table.Row
	addDetail := func(label, value string) {
		labels = append(labels, label)
		details = append(details, value)
	}
	var errs []error
	for _, s := range list {
		st, err := a.read(ctx, s)
		if err != nil {
			st = gamehost.Status{State: "unavailable"}
			errs = append(errs, fmt.Errorf("%s: %w", s.ID, err))
		}
		// Earlier controller reads may have taken long enough for the probe
		// to expire or for the server to have restarted since it was taken.
		now := time.Now()
		up, p, world := "-", "-", "-"
		live := probes[s]
		fresh := live.fresh(now)
		if h := st.Health; h != nil && h.UptimeSeconds != nil {
			uptime := time.Duration(*h.UptimeSeconds) * time.Second
			up = uptime.String()
			fresh = fresh && now.Sub(live.checkedAt) <= uptime
		}
		// A mode such as Duels may load a different world from the launch save.
		if gamehost.IsStopped(st.State) {
			world = selected(st)
		} else if st.State == "running" && st.Stage == "" && fresh {
			p = live.players
			if live.world != "" {
				world = live.world
			}
		}
		if note := stage(st); note != "" {
			world += "  [" + note + "]"
		}
		rows = append(rows, table.Row{s.ID, a.state(st.State), fmt.Sprint(s.Port), p, up, world})
		if st.Problem != "" {
			fmt.Fprintf(a.errOut, "%s: %s\n", s.ID, clean(st.Problem))
		}
		if detail {
			if st.State == "running" && selected(st) != world {
				addDetail("Launch save", selected(st))
			}
			if st.Selected != "" {
				addDetail("Save ID", worldIDs(st)[st.Selected])
			}
			if h := st.Health; h != nil {
				if h.CPUPercent != nil {
					addDetail("CPU", fmt.Sprintf("%.1f%%", *h.CPUPercent))
				}
				if h.MemoryBytes != nil {
					addDetail("RAM", fmt.Sprintf("%.1f MiB", float64(*h.MemoryBytes)/(1<<20)))
				}
				if h.Restarts != nil {
					addDetail("Restarts", fmt.Sprint(*h.Restarts))
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if _, err := fmt.Fprintln(a.out, a.renderStatus(rows)); err != nil {
		return err
	}
	if len(details) > 0 {
		render := a.renderTable
		if a.width == 0 {
			render = a.stackFields
		}
		if _, err := fmt.Fprintln(a.out, render(labels, []table.Row{details})); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

// Expand ambiguous prefixes so every ID we display can be pasted back in.
func worldIDs(st gamehost.Status) map[string]string {
	prefix := func(id string) string { return id[:min(12, len(id))] }
	counts := map[string]int{}
	for _, w := range st.Worlds {
		counts[prefix(w.ID)]++
	}
	ids := map[string]string{st.Selected: clean(st.Selected)}
	for _, w := range st.Worlds {
		id := prefix(w.ID)
		if counts[id] > 1 {
			id = w.ID
		}
		ids[w.ID] = clean(id)
	}
	return ids
}

// Tab only inserts names that need no shell quoting.
var plainName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func (a app) worlds(st gamehost.Status, complete, showIDs bool) error {
	if st.Problem != "" && !complete {
		fmt.Fprintln(a.errOut, clean(st.Problem))
	}
	if len(st.Worlds) == 0 {
		if !complete {
			fmt.Fprintln(a.out, "No saved worlds.")
		}
		return nil
	}
	names := make(map[string]int, len(st.Worlds))
	for _, w := range st.Worlds {
		names[w.Name]++
		if names[w.Name] > 1 {
			showIDs = true
		}
	}
	ids := worldIDs(st)
	if complete {
		for _, w := range st.Worlds {
			item := ids[w.ID]
			if names[w.Name] == 1 && plainName.MatchString(w.Name) {
				item = w.Name
			}
			fmt.Fprintln(a.out, item)
		}
		return nil
	}
	header := table.Row{"World", "Saved", "Size"}
	if showIDs {
		header = append(header, "ID")
	}
	rows := make([]table.Row, 0, len(st.Worlds))
	for _, w := range st.Worlds {
		name := "  " + clean(w.Name)
		if w.ID == st.Selected {
			name = "* " + clean(w.Name)
			if a.color {
				name = "\033[32m" + name + "\033[0m"
			}
		}
		row := table.Row{name, time.UnixMilli(w.Updated).UTC().Format("2006-01-02 15:04"), fmt.Sprintf("%.1f MiB", float64(w.Bytes)/(1<<20))}
		if showIDs {
			row = append(row, ids[w.ID])
		}
		rows = append(rows, row)
	}
	_, err := fmt.Fprintln(a.out, a.renderTable(header, rows))
	return err
}
