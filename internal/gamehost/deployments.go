package gamehost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"resin/tavernkeep/internal/packs"
)

const UploadLimit = packs.MaxUpload + (1 << 20) // Allow for multipart headers.

type change struct {
	mode, action, revision, upload string
	files                          []string
	edit                           packs.Edit
	config                         string
	number                         int
}

// Stream into a private directory. Use the raw filename so traversal attempts
// cannot silently turn into valid basenames. No user paths reach the runner.
func (d *change) read(r *http.Request) error {
	reader, err := r.MultipartReader()
	if err != nil {
		return errors.New("Expected a multipart upload.")
	}
	var mod, enabled, number string
	fields := map[string]*string{
		"mode": &d.mode, "action": &d.action, "revision": &d.revision,
		"mod": &mod, "enabled": &enabled, "name": &d.config, "number": &number,
	}
	seen := map[string]bool{}
	remaining := int64(packs.MaxUpload)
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
			lower := strings.ToLower(name)
			if !packs.ValidUpload(name) || seen[lower] {
				return errors.New("Use unique original .tmod and ModName_ConfigName.json filenames.")
			}
			seen[lower] = true
			size, err := saveUpload(d.upload, name, p, remaining)
			if err != nil {
				return err
			}
			remaining -= size
			d.files = append(d.files, name)
			continue
		}
		limit := 128
		if key == "name" {
			limit = packs.MaxFilename
		}
		v, err := io.ReadAll(io.LimitReader(p, int64(limit+1)))
		if err != nil || len(v) == 0 || len(v) > limit || params["filename"] != "" || seen[key] {
			return errors.New("Invalid deployment fields.")
		}
		if fields[key] == nil {
			return errors.New("Unknown deployment field.")
		}
		seen[key] = true
		*fields[key] = string(v)
	}
	if d.action == "restore" {
		n, err := strconv.Atoi(number)
		if err != nil || n < 1 || strconv.Itoa(n) != number {
			return errors.New("Choose a valid release number.")
		}
		d.number = n
	} else if number != "" {
		return errors.New("Unexpected release number.")
	}
	return d.validate(mod, enabled)
}

func saveUpload(dir, name string, src io.Reader, remaining int64) (int64, error) {
	limit := min(remaining, packs.FileLimit(name))
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	size, err := io.Copy(f, io.LimitReader(src, limit+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil || size == 0 || size > limit {
		return 0, errors.New("Check the files. Limit 128 MiB total and 1 MiB per JSON file.")
	}
	return size, nil
}

func (d *change) validate(mod, enabled string) error {
	if (d.action == "stage" || d.action == "init") != (len(d.files) > 0) {
		return errors.New("Choose files to stage.")
	}
	if d.action == "toggle" {
		if !packs.ValidUpload(mod+".tmod") || (enabled != "true" && enabled != "false") {
			return errors.New("Choose a mod and its enabled state.")
		}
		d.edit.Toggle = &packs.Toggle{Mod: mod, Enabled: enabled == "true"}
	} else if mod != "" || enabled != "" {
		return errors.New("Unexpected mod fields.")
	}
	if (d.action == "config") != (d.config != "") || d.config != "" && !packs.ValidConfigName(d.config) {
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
	if _, ok := LookupMode(d.mode); !ok {
		fail(400, errors.New("Invalid gamemode."))
		return
	}
	// Upload time is outside this lock. A stale revision can never overwrite
	// the changes that another admin made while these files were in transit.
	h.releases.Lock()
	defer h.releases.Unlock()
	dir := filepath.Join(h.config.PackRoot, d.mode)
	index, err := deploymentIndex(dir)
	if d.action == "init" {
		if !errors.Is(err, errUnseeded) {
			fail(409, errors.New("Gamemode is already configured or inaccessible."))
			return
		}
		index = releaseIndex{}
	} else if err != nil {
		fail(503, err)
		return
	}
	if r.Method == http.MethodPost && d.revision != index.Revision {
		fail(409, errors.New("The package changed. Refresh before trying again."))
		return
	}
	if d.action != "" && d.action != "config" {
		if err := h.updateRelease(dir, &index, d, actor); err != nil {
			fail(409, err)
			return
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

func (h *Host) modeServers(mode string) []string {
	ids := []string{}
	for _, s := range h.config.Servers {
		if ServerMode(s.ID) == mode {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func (h *Host) updateRelease(dir string, idx *releaseIndex, d change, actor string) error {
	destination := dir
	previous := idx.Active
	selected := idx.selected()
	entry := Audit{At: time.Now().UnixMilli(), Actor: actor, Action: d.action, Targets: []string{}, Files: d.files}
	switch d.action {
	case "init":
		// Publish the first release and index together so a failed import can be retried.
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			return errors.New("Check the existing gamemode directory before importing.")
		}
		seed, err := os.MkdirTemp(h.config.PackRoot, ".seed-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(seed)
		dir = filepath.Join(seed, "mode")
		if err := os.Mkdir(filepath.Join(seed, "Mods"), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(seed, "Mods", "enabled.json"), []byte("[]"), 0600); err != nil {
			return err
		}
		if entry.Release, err = publish(dir, seed, d); err != nil {
			return err
		}
	case "stage", "toggle":
		base := releaseDir(dir, selected)
		if err := packs.Verify(base, selected); err != nil {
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
		if id == selected {
			return errors.New("The uploaded files are already in this package.")
		}
		entry.Release, entry.Result, idx.Staged = id, "staged", id
		if id == idx.Active {
			idx.Staged = ""
		}
	case "discard":
		if idx.Staged == "" {
			return errors.New("There is no staged package.")
		}
		entry.Release, entry.Result, idx.Staged = idx.Staged, "discarded", ""
	case "apply", "restore":
		var err error
		if d.action == "restore" {
			selected, err = idx.restore(dir, d.mode, d.number)
			if err != nil {
				return err
			}
			entry.RestoredFrom = d.number
		} else {
			if idx.Staged == "" {
				return errors.New("Stage changes first.")
			}
			if err := packs.Verify(releaseDir(dir, selected), selected); err != nil {
				return err
			}
		}
		if entry.Files, err = changes(dir, previous, selected); err != nil {
			return err
		}
		entry.Release = selected
	default:
		return errors.New("Unsupported deployment action.")
	}
	if d.action == "init" || d.action == "apply" || d.action == "restore" {
		entry.Targets = h.modeServers(d.mode)
		if d.action == "init" && len(entry.Targets) == 0 {
			return errors.New("No servers for this gamemode.")
		}
		idx.Active, idx.Staged = entry.Release, ""
		entry.Result = "assigned"
	}
	// Serialize pack changes with each server's own start/stop/generate gate.
	// The controller already serializes release writes. A game that is
	// running keeps its own installed copy until its next launch.
	for _, id := range entry.Targets {
		s := h.servers[id]
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending {
			return errors.New("Wait for this gamemode's servers to finish changing state.")
		}
	}
	if err := idx.save(dir, previous, entry); err != nil {
		return err
	}
	if d.action == "init" {
		if err := os.Rename(dir, destination); err != nil {
			return err
		}
	}
	log.Printf("actor=%s mode=%s deployment=%s release=%s targets=%v", entry.Actor, d.mode, entry.Action, entry.Release, entry.Targets)
	if d.action != "init" {
		h.prune(d.mode, dir, *idx)
	}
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
