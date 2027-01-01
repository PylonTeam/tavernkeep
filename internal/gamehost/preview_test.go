package gamehost

import (
	"bytes"
	"compress/gzip"
	"errors"
	"testing"

	"resin/tavernkeep/internal/worldgen"
)

func TestPreviewSocket(t *testing.T) {
	cfg, h, units, client := deploymentFixture(t)
	server := cfg.Servers[0]
	s := h.servers[server.ID]
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	z.Write([]byte{1, 0, 2, 0})
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	s.pending = true
	s.transition("generating", "")
	frame := &worldgen.Preview{Sequence: 4, Width: 1, Height: 2, Gzip: buf.Bytes()}
	s.generation = &worldgen.Progress{Preview: frame}
	ctx := t.Context()
	st, err := client.Send(ctx, server.request("read", Status{}))
	if err != nil || st.Generation == nil || st.Generation.Preview == nil ||
		st.Generation.Preview.Sequence != 4 || len(st.Generation.Preview.Gzip) != 0 {
		t.Fatalf("bad preview metadata: %+v %v", st, err)
	}
	r := PreviewRequest{Server: server.ID, Port: server.Port, Revision: st.Revision, Sequence: 4}
	got, err := client.Preview(ctx, r)
	if err != nil || !bytes.Equal(got, buf.Bytes()) {
		t.Fatal("host transport altered the compressed frame", err)
	}
	reject := func(request PreviewRequest, want error) {
		t.Helper()
		if got, err := client.Preview(ctx, request); len(got) != 0 || !errors.Is(err, want) {
			t.Fatalf("unexpected frame for %+v: %d bytes, %v", request, len(got), err)
		}
	}
	bad := r
	bad.Sequence = 0
	reject(bad, ErrUnavailable)
	bad = r
	bad.Revision = ""
	reject(bad, ErrUnavailable)
	bad = r
	bad.Port++
	reject(bad, ErrUnavailable)
	bad = r
	bad.Sequence++
	reject(bad, ErrPreviewChanged)
	bad = r
	bad.Revision = "previous"
	reject(bad, ErrPreviewChanged)
	s.mu.Lock()
	s.generation = &worldgen.Progress{Preview: &worldgen.Preview{Sequence: 5, Gzip: buf.Bytes()}}
	s.mu.Unlock()
	reject(r, ErrPreviewChanged)
	s.mu.Lock()
	s.transition("stopped", "")
	s.pending = false
	r.Revision = s.revision
	s.mu.Unlock()
	reject(r, ErrPreviewChanged)
	s.mu.Lock()
	s.transition("generating", "")
	s.generation = &worldgen.Progress{Preview: frame}
	s.mu.Unlock()
	r.Revision = st.Revision
	reject(r, ErrPreviewChanged)
	if units.operations() != "" {
		t.Fatal("preview requests touched a service")
	}
}
