package gateway

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveCompressed(t *testing.T, accept string, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/grid", nil)
	if accept != "" {
		r.Header.Set("Accept-Encoding", accept)
	}
	w := httptest.NewRecorder()
	Compress(h).ServeHTTP(w, r)
	return w
}

func TestCompressGzipsLargeJSONForAClientThatAcceptsIt(t *testing.T) {
	body := `{"cells":{` + strings.Repeat(`"m:2027-01:PRJ-001":1234.5,`, 400) + `"x":1}}`
	w := serveCompressed(t, "gzip, deflate, br", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"rev-7"`)
		jsonOK(w, map[string]any{"raw": body})
	})
	if w.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("headers = %v, want gzip with Vary", w.Header())
	}
	if w.Header().Get("ETag") != `"rev-7"` {
		t.Errorf("ETag = %q, want it kept as the gateway made it", w.Header().Get("ETag"))
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(zr)
	if !bytes.Contains(got, []byte("PRJ-001")) || w.Body.Len() >= len(got)/3 {
		t.Errorf("compressed %d bytes into %d", len(got), w.Body.Len())
	}
}

func TestCompressLeavesEverythingElseAsItWas(t *testing.T) {
	big := strings.Repeat("x", 5000)
	cases := []struct {
		name, accept string
		h            http.HandlerFunc
	}{
		{"no Accept-Encoding", "", func(w http.ResponseWriter, _ *http.Request) { jsonOK(w, big) }},
		{"gzip refused", "gzip;q=0, br", func(w http.ResponseWriter, _ *http.Request) { jsonOK(w, big) }},
		{"small JSON", "gzip", func(w http.ResponseWriter, _ *http.Request) { jsonOK(w, map[string]string{"status": "ok"}) }},
		{"a file", "gzip", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
			_, _ = w.Write([]byte(big))
		}},
		{"not modified", "gzip", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotModified)
		}},
		{"an error", "gzip", func(w http.ResponseWriter, _ *http.Request) { jsonErr(w, http.ErrBodyNotAllowed, http.StatusConflict) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plain := httptest.NewRecorder()
			c.h(plain, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			w := serveCompressed(t, c.accept, c.h)
			if w.Header().Get("Content-Encoding") != "" || w.Code != plain.Code || w.Body.String() != plain.Body.String() {
				t.Errorf("got %d %q (%v), want %d %q as is", w.Code, w.Body.String()[:min(40, w.Body.Len())], w.Header(), plain.Code,
					plain.Body.String()[:min(40, plain.Body.Len())])
			}
		})
	}
}

// A stream of server-sent events (the AI chat) is flushed event by event,
// uncompressed.
func TestCompressStreamsEventsAsTheyAreFlushed(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/ai/chat", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	Compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("the wrapped writer must still flush")
		}
		_, _ = w.Write([]byte("data: one\n\n"))
		f.Flush()
		if !w.(*compressWriter).decided || !strings.Contains(w.(*compressWriter).ResponseWriter.(*httptest.ResponseRecorder).Body.String(), "data: one") {
			t.Error("the first event was not sent at its flush")
		}
		_, _ = w.Write([]byte("data: two\n\n"))
	})).ServeHTTP(w, r)
	if w.Header().Get("Content-Encoding") != "" || w.Body.String() != "data: one\n\ndata: two\n\n" {
		t.Errorf("stream = %q (%v)", w.Body.String(), w.Header())
	}
}
