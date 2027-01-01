package gamehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"resin/tavernkeep/internal/worldgen"
)

type PreviewRequest struct {
	Server   string `json:"server"`
	Port     int    `json:"port"`
	Revision string `json:"revision"`
	Sequence uint32 `json:"sequence"`
}

func (r PreviewRequest) ValidFrame() bool {
	return r.Revision != "" && r.Sequence != 0
}

var ErrPreviewChanged = errors.New("world preview changed")

// Each generation gets its own revision. Pair it with the frame number so a
// stale request can never fetch another world's pixels or the wrong dimensions.
func (s *instance) preview(r PreviewRequest) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != "generating" || s.revision != r.Revision || s.generation == nil {
		return nil
	}
	p := s.generation.Preview
	if p == nil || p.Sequence != r.Sequence {
		return nil
	}
	return p.Gzip
}

func (h *Host) servePreview(w http.ResponseWriter, dec *json.Decoder) {
	var r PreviewRequest
	if dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF || !r.ValidFrame() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s := h.server(r.Server, r.Port)
	if s == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	// Release the instance lock before writing to a potentially slow client.
	frame := s.preview(r)
	if len(frame) == 0 {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Encoding", "gzip")
	w.Write(frame)
}

func (c Client) Preview(ctx context.Context, r PreviewRequest) ([]byte, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://host/preview", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Explicit negotiation keeps Go from transparently decoding the gzip body.
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusConflict {
		return nil, ErrPreviewChanged
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/octet-stream" ||
		res.Header.Get("Content-Encoding") != "gzip" || res.ContentLength > worldgen.MaxPreviewBytes {
		return nil, ErrUnavailable
	}
	frame, err := io.ReadAll(io.LimitReader(res.Body, worldgen.MaxPreviewBytes+1))
	if err != nil || len(frame) == 0 || len(frame) > worldgen.MaxPreviewBytes {
		return nil, ErrUnavailable
	}
	return frame, nil
}
