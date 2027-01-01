package gamehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	controlTimeout        = 5 * time.Second
	consoleDeadlineHeader = "X-Pylon-Console-Deadline"
)

// ServeHTTP is bound only to the host's group-restricted Unix socket.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet && r.URL.Path == "/readiness" {
		// The wrapper creates this socket at "Server started" and removes
		// it before exit. Only send hints. The game probe confirms status.
		ready := Readiness{Sockets: make(map[string]int64, len(h.servers))}
		withTransitions := r.URL.Query().Get("transitions") == "1"
		if withTransitions {
			ready.Transitions = make(map[string]string)
		}
		for id, s := range h.servers {
			info, err := os.Lstat(filepath.Join(s.config.WorldDir, consoleSocket))
			switch {
			case errors.Is(err, os.ErrNotExist):
				ready.Sockets[id] = 0
			case err == nil && info.Mode()&os.ModeSocket != 0:
				ready.Sockets[id] = info.ModTime().UnixNano()
			}
			if withTransitions {
				if hint := s.transitionHint(); hint != "" {
					ready.Transitions[id] = hint
				}
			}
		}
		if withTransitions {
			json.NewEncoder(w).Encode(ready)
		} else {
			json.NewEncoder(w).Encode(ready.Sockets)
		}
		return
	}
	if r.URL.Path == "/deployments" {
		h.deployments(w, r)
		return
	}
	var request Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if r.Method == http.MethodPost && r.URL.Path == "/preview" {
		h.servePreview(w, dec)
		return
	}
	if r.Method != "POST" || r.URL.Path != "/control" || dec.Decode(&request) != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ctx := h.ctx
	if request.Action == ActionConsole {
		// HTTP propagates a disconnect, but the client's deadline does not
		// cross the Unix socket. Cap older clients at the same five seconds.
		deadline := time.Now().Add(controlTimeout)
		if raw := r.Header.Get(consoleDeadlineHeader); raw != "" {
			ns, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if d := time.Unix(0, ns); d.Before(deadline) {
				deadline = d
			}
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(r.Context(), deadline)
		defer cancel()
		stop := context.AfterFunc(h.ctx, cancel)
		defer stop()
	}
	result, err := h.applyContext(ctx, request)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusConflict)
		}
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(result)
}

type Client struct{ http *http.Client }

func NewClient(socket string) Client {
	return Client{&http.Client{Timeout: controlTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}}}}
}

var ErrUnavailable = errors.New("The Linux host is unavailable. Check its state before trying again.")

// Readiness contains console socket timestamps (zero for a closed socket)
// and coarse action names. Never forward the host operation or its details.
type Readiness struct {
	Sockets     map[string]int64  `json:"sockets"`
	Transitions map[string]string `json:"transitions,omitempty"`
}

func (c Client) Readiness(ctx context.Context) (Readiness, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://host/readiness?transitions=1", nil)
	if err != nil {
		return Readiness{}, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return Readiness{}, err
	}
	defer res.Body.Close()
	var ready Readiness
	data, err := io.ReadAll(io.LimitReader(res.Body, 8193))
	if err != nil || len(data) > 8192 || res.StatusCode != http.StatusOK || json.Unmarshal(data, &ready) != nil {
		return Readiness{}, ErrUnavailable
	}
	// Older controllers ignore the query parameter and return the bare map.
	if ready.Sockets == nil && (json.Unmarshal(data, &ready.Sockets) != nil || ready.Sockets == nil) {
		return Readiness{}, ErrUnavailable
	}
	return ready, nil
}

func (c Client) Send(ctx context.Context, r Request) (Status, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return Status{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://host/control", bytes.NewReader(data))
	if err != nil {
		return Status{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.Action == ActionConsole {
		deadline := time.Now().Add(controlTimeout)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		req.Header.Set(consoleDeadlineHeader, strconv.FormatInt(deadline.UnixNano(), 10))
	}
	res, err := c.http.Do(req)
	if err != nil {
		return Status{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer res.Body.Close()
	var reply struct {
		Status
		Error string `json:"error"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&reply) != nil {
		return Status{}, ErrUnavailable
	}
	if res.StatusCode == http.StatusConflict && reply.Error != "" {
		return Status{}, errors.New(reply.Error)
	}
	if res.StatusCode != http.StatusOK || reply.Revision == "" {
		return Status{}, ErrUnavailable
	}
	return reply.Status, nil
}
