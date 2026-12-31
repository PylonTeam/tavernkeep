package gamehost

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"resin/tavernkeep/internal/packs"
)

const UploadLimit = 129 << 20 // 128 MiB plus multipart headers

type change struct {
	mode, action, revision, upload string
	targets, files                 []string
	edit                           packs.Edit
	config                         string
}

// Stream into a private directory. Use the raw filename so traversal attempts
// cannot silently turn into valid basenames. No user paths reach the runner.
func (d *change) read(r *http.Request) error {
	reader, err := r.MultipartReader()
	if err != nil {
		return errors.New("Expected a multipart upload.")
	}
	fields := map[string]bool{}
	var mod, enabled string
	remaining := int64(128 << 20)
	for n := 0; ; n++ {
		p, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil || n >= 100 {
			return errors.New("Invalid or oversized upload.")
		}
		_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
		if err != nil {
			return errors.New("Invalid upload header.")
		}
		key := p.FormName()
		if key == "files" {
			name := params["filename"]
			if !packs.ValidUpload(name) || fields[strings.ToLower(name)] {
				return errors.New("Use unique original .tmod and ModName_ConfigName.json filenames.")
			}
			fields[strings.ToLower(name)] = true
			limit := remaining
			if filepath.Ext(name) == ".json" {
				limit = min(limit, 1<<20)
			}
			f, err := os.OpenFile(filepath.Join(d.upload, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			size, err := io.Copy(f, io.LimitReader(p, limit+1))
			closeErr := f.Close()
			if err != nil || closeErr != nil || size <= 0 || size > limit {
				return errors.New("Check the files. Limit 128 MiB total and 1 MiB per JSON file.")
			}
			remaining -= size
			d.files = append(d.files, name)
			continue
		}
		limit := 128
		if key == "name" {
			limit = 160 // Config filenames use the same limit as file uploads.
		}
		v, err := io.ReadAll(io.LimitReader(p, int64(limit+1)))
		if err != nil || len(v) == 0 || len(v) > limit || params["filename"] != "" || (key != "targets" && fields[key]) {
			return errors.New("Invalid deployment fields.")
		}
		fields[key] = true
		switch key {
		case "mode":
			d.mode = string(v)
		case "action":
			d.action = string(v)
		case "revision":
			d.revision = string(v)
		case "targets":
			d.targets = append(d.targets, string(v))
		case "mod":
			mod = string(v)
		case "enabled":
			enabled = string(v)
		case "name":
			d.config = string(v)
		default:
			return errors.New("Unknown deployment field.")
		}
	}
	targeted := d.action == "deploy" || d.action == "override" || d.action == "inherit"
	if (d.action == "stage" || d.action == "init") != (len(d.files) > 0) || targeted != (len(d.targets) > 0) {
		return errors.New("Choose files to stage or servers to deploy to.")
	}
	if d.action == "toggle" {
		if !packs.ValidUpload(mod+".tmod") || (enabled != "true" && enabled != "false") {
			return errors.New("Choose a mod and its enabled state.")
		}
		d.edit.Toggle = &packs.Toggle{Mod: mod, Enabled: enabled == "true"}
	} else if mod != "" || enabled != "" {
		return errors.New("Unexpected mod fields.")
	}
	if (d.action == "config") != (d.config != "") || d.config != "" && (!packs.ValidUpload(d.config) || !strings.HasSuffix(d.config, ".json")) {
		return errors.New("Choose a valid config filename.")
	}
	return nil
}

func (h *Host) deployments(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, err error) {
		var path *os.PathError
		if errors.As(err, &path) {
			log.Printf("package storage: %v", err)
			code = http.StatusServiceUnavailable
			err = errors.New("Cannot access package storage. Check host permissions and disk space.")
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
	if h.config.PackRoot == "" {
		fail(503, errors.New("Deployment storage is not configured on this host."))
		return
	}
	d := change{mode: r.URL.Query().Get("mode")}
	actor := r.Header.Get("X-Pylon-Actor")
	switch r.Method {
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, UploadLimit)
		var err error
		d.upload, err = os.MkdirTemp(h.config.PackRoot, ".upload-")
		if err != nil {
			fail(503, err)
			return
		}
		defer os.RemoveAll(d.upload)
		if err = d.read(r); err != nil {
			fail(400, err)
			return
		}
		if d.action == "" || d.action == "init" && actor != "" {
			fail(400, errors.New("Unsupported deployment action."))
			return
		}
	case http.MethodGet:
	default:
		fail(405, errors.New("Unsupported method."))
		return
	}
	if actor == "" {
		actor = "CLI"
	}
	if d.mode != "adventure" && d.mode != "arenas" && d.mode != "duels" {
		fail(400, errors.New("Invalid gamemode."))
		return
	}
	// Upload time is outside this lock. A stale revision can never overwrite
	// the changes that another admin made while these files were in transit.
	h.releases.Lock()
	defer h.releases.Unlock()
	dir := filepath.Join(h.config.PackRoot, d.mode)
	index, err := loadIndex(dir)
	if d.action == "init" {
		if !errors.Is(err, errUnseeded) {
			fail(409, errors.New("Gamemode is already configured or inaccessible."))
			return
		}
		index = releaseIndex{Assigned: map[string]string{}}
	} else if err != nil {
		fail(503, err)
		return
	}
	if r.Method == http.MethodPost {
		if d.revision != index.Revision {
			fail(409, errors.New("The package changed. Refresh before trying again."))
			return
		}
		if d.action != "config" {
			if err = h.updateRelease(dir, &index, d, actor); err != nil {
				fail(409, err)
				return
			}
		}
	}
	view, err := h.overview(d.mode, dir, index)
	if err != nil {
		fail(503, err)
		return
	}
	if d.action == "config" {
		id := index.selected()
		raw, err := packs.Config(releaseDir(dir, id), id, d.config)
		if err != nil {
			fail(409, err)
			return
		}
		view.Config = &ModConfig{Name: d.config, Raw: raw}
	}
	json.NewEncoder(w).Encode(view)
}

func (h *Host) updateRelease(dir string, idx *releaseIndex, d change, actor string) error {
	destination := dir
	previous := idx.Active
	selected := idx.selected()
	entry := Audit{At: time.Now().UnixMilli(), Actor: actor, Action: d.action, Targets: []string{}, Files: d.files}
	switch d.action {
	case "init", "stage", "toggle":
		base := releaseDir(dir, selected)
		if d.action == "init" {
			// Publish the first release and index together. A failed import
			// must leave legacy servers free to start with their current files.
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				return errors.New("Check the existing gamemode directory before importing.")
			}
			var err error
			base, err = os.MkdirTemp(h.config.PackRoot, ".seed-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(base)
			dir = filepath.Join(base, "mode")
			for _, sub := range []string{"Mods", "ModConfigs"} {
				if err := os.Mkdir(filepath.Join(base, sub), 0700); err != nil {
					return err
				}
			}
			if err := os.WriteFile(filepath.Join(base, "Mods", "enabled.json"), []byte("[]"), 0600); err != nil {
				return err
			}
		} else if err := packs.Verify(base, selected); err != nil {
			return err
		}
		if idx.Staged != "" {
			d.edit.ActiveDir = releaseDir(dir, idx.Active)
		}
		if toggle := d.edit.Toggle; toggle != nil {
			entry.Action = "disable"
			if toggle.Enabled {
				entry.Action = "enable"
			}
			entry.Files = []string{toggle.Mod + ".tmod"}
		}
		id, err := publish(dir, base, d)
		if err != nil {
			return err
		}
		entry.Release = id
		if d.action == "init" {
			idx.Active = id
			for _, s := range h.config.Servers {
				if gameMode(s.ID) == d.mode {
					idx.Assigned[s.ID] = id
					entry.Targets = append(entry.Targets, s.ID)
				}
			}
			if len(entry.Targets) == 0 {
				return errors.New("No servers for this gamemode.")
			}
			entry.Result = "assigned"
		} else {
			if id == selected {
				return errors.New("The uploaded files are already in this package.")
			}
			idx.Staged = id
			if id == idx.Active {
				idx.Staged = ""
			}
			entry.Result = "staged"
		}
	case "discard":
		if idx.Staged == "" {
			return errors.New("There is no staged package.")
		}
		entry.Release, entry.Result, idx.Staged = idx.Staged, "discarded", ""
	case "apply", "override", "inherit", "deploy":
		if (d.action == "apply" || d.action == "override") && idx.Staged == "" {
			return errors.New("Stage changes first.")
		}
		if d.action == "inherit" && idx.Staged != "" {
			return errors.New("Apply or discard staged changes first.")
		}
		if d.action == "apply" {
			for _, s := range h.config.Servers {
				if gameMode(s.ID) == d.mode && idx.assigned(s.ID) == previous {
					d.targets = append(d.targets, s.ID)
				}
			}
		}
		if err := packs.Verify(releaseDir(dir, selected), selected); err != nil {
			return err
		}
		for _, id := range d.targets {
			s := h.servers[id]
			if s == nil || gameMode(id) != d.mode || slices.Contains(entry.Targets, id) {
				return errors.New("Choose distinct servers of the selected gamemode.")
			}
			entry.Targets = append(entry.Targets, id)
			idx.Assigned[id] = selected
		}
		// Older clients explicitly select servers and promote the draft.
		// Only the new override action creates a separate test release.
		if d.action == "apply" || d.action == "deploy" {
			idx.Active = selected
		}
		idx.Staged = ""
		entry.Release, entry.Result = selected, "assigned"
	default:
		return errors.New("Unsupported deployment action.")
	}
	// Serialize assignments with the slot's own start/stop/generate gate.
	// The controller already serializes release writes. A game that is
	// running keeps its own installed copy until its next launch.
	for _, id := range entry.Targets {
		s := h.servers[id]
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending {
			return errors.New("Wait for the selected servers to finish changing state.")
		}
	}
	idx.Revision = rand.Text()
	idx.History = append([]Audit{entry}, idx.History[:min(49, len(idx.History))]...)
	data, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	if previous != idx.Active {
		if err = linkDefault(dir, idx.Active); err != nil {
			return err
		}
	}
	if err = replaceFile(filepath.Join(dir, "index.json"), data); err != nil {
		if previous != "" && previous != idx.Active {
			return errors.Join(err, linkDefault(dir, previous))
		}
		return err
	}
	if d.action == "init" {
		if err = os.Rename(dir, destination); err != nil {
			return err
		}
	}
	log.Printf("actor=%s mode=%s deployment=%s release=%s targets=%v", entry.Actor, d.mode, entry.Action, entry.Release, entry.Targets)
	return nil
}

// Deploy forwards a bounded stream on the same local-only socket. Only the
// authenticated Steam ID is passed to the host. Never forward cookies.
func (c Client) Deploy(ctx context.Context, mode, actor, contentType string, body io.Reader) (Deployment, int, error) {
	var view Deployment
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://host/deployments?mode="+url.QueryEscape(mode), body)
	if err != nil {
		return view, 503, ErrUnavailable
	}
	req.Header.Set("X-Pylon-Actor", actor)
	req.Header.Set("Content-Type", contentType)
	client := *c.http
	client.Timeout = 3 * time.Minute
	res, err := client.Do(req)
	if err != nil {
		return view, 503, ErrUnavailable
	}
	defer res.Body.Close()
	// A 1 MiB config can expand sixfold through JSON escaping.
	dec := json.NewDecoder(io.LimitReader(res.Body, 12<<20))
	if res.StatusCode != 200 {
		var response struct{ Error string }
		if dec.Decode(&response) != nil || response.Error == "" {
			return view, 503, ErrUnavailable
		}
		return view, res.StatusCode, errors.New(response.Error)
	}
	if dec.Decode(&view) != nil || view.Revision == "" {
		return view, 503, ErrUnavailable
	}
	return view, 200, nil
}
