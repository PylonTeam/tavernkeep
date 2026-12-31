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
	"time"
)

// ServeHTTP is bound only to the host's group-restricted Unix socket.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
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
	result, err := h.Apply(request)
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
	return Client{&http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}}}}
}

var ErrUnavailable = errors.New("The Linux host is unavailable. Check its state before trying again.")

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
