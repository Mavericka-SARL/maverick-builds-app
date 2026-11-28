package gateway

// Compressed answers. The gateway answered every request uncompressed, and
// nothing in front of it compressed either (the Playground's Traefik, a
// Compose install's Caddy): a dashboard's grid read of a 31-dimension model
// was ~1 MB of JSON, one portfolio grid 32 MB, each sent as it was over the
// person's connection (2026-11-28). JSON of that kind shrinks five- to
// fifteen-fold (972 KB → 142 KB, 31 MB → 2.2 MB) for a few milliseconds of
// CPU per megabyte.
//
// Compress gzips an answer when the request accepts gzip and the answer is
// JSON of at least compressMinBytes. Anything else — a file download, a
// stream of server-sent events (the AI chat), a 304, a small answer — goes
// out exactly as before. The answer's ETag is kept as it is: a 304 compares
// the tag the gateway made, whichever encoding carried the body.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
)

// compressMinBytes: below this an answer goes out as it is — gzip's own
// header and the work would cost more than they save.
const compressMinBytes = 1400

var gzipWriters = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(nil, 5)
	return w
}}

// Compress wraps next so its JSON answers are gzipped for a client that
// accepts it.
func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &compressWriter{ResponseWriter: w}
		defer cw.finish()
		next.ServeHTTP(cw, r)
	})
}

// acceptsGzip reports whether an Accept-Encoding header admits gzip (not
// "gzip;q=0").
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q := strings.ReplaceAll(strings.TrimSpace(params), " ", "")
		return q != "q=0" && q != "q=0.0" && q != "q=0.00" && q != "q=0.000"
	}
	return false
}

// compressWriter holds an answer back until it knows whether to compress
// it: the status and headers, then up to compressMinBytes of body.
type compressWriter struct {
	http.ResponseWriter
	status  int
	decided bool
	gz      *gzip.Writer
	buf     bytes.Buffer
}

func (cw *compressWriter) WriteHeader(status int) {
	if cw.status != 0 {
		return
	}
	cw.status = status
	// An answer with no body to compress, or one already encoded or not
	// JSON, goes out at once as it is.
	if !compressible(status, cw.Header()) {
		cw.passThrough()
	}
}

func (cw *compressWriter) Write(p []byte) (int, error) {
	if cw.status == 0 {
		cw.WriteHeader(http.StatusOK)
	}
	if cw.decided {
		if cw.gz != nil {
			return cw.gz.Write(p)
		}
		return cw.ResponseWriter.Write(p)
	}
	cw.buf.Write(p)
	if cw.buf.Len() >= compressMinBytes {
		cw.startGzip()
	}
	return len(p), nil
}

// passThrough sends the status and whatever is held back, uncompressed;
// what follows is written straight through.
func (cw *compressWriter) passThrough() {
	cw.decided = true
	cw.ResponseWriter.WriteHeader(cw.status)
	if cw.buf.Len() > 0 {
		_, _ = cw.ResponseWriter.Write(cw.buf.Bytes())
		cw.buf.Reset()
	}
}

func (cw *compressWriter) startGzip() {
	cw.decided = true
	h := cw.Header()
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	h.Del("Content-Length")
	cw.ResponseWriter.WriteHeader(cw.status)
	cw.gz = gzipWriters.Get().(*gzip.Writer)
	cw.gz.Reset(cw.ResponseWriter)
	_, _ = cw.gz.Write(cw.buf.Bytes())
	cw.buf.Reset()
}

// finish ends the answer: a short one goes out as it is, a compressed one
// gets gzip's trailer.
func (cw *compressWriter) finish() {
	if !cw.decided {
		if cw.status == 0 {
			// The handler wrote nothing: net/http answers 200 with no body.
			return
		}
		cw.passThrough()
		return
	}
	if cw.gz != nil {
		_ = cw.gz.Close()
		gzipWriters.Put(cw.gz)
		cw.gz = nil
	}
}

// Flush sends what is written so far (a streamed answer).
func (cw *compressWriter) Flush() {
	if !cw.decided {
		if cw.status == 0 {
			cw.status = http.StatusOK
		}
		cw.passThrough()
	}
	if cw.gz != nil {
		_ = cw.gz.Flush()
	}
	if f, ok := cw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack hands the connection over (a protocol upgrade) when nothing has
// been written yet.
func (cw *compressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := cw.ResponseWriter.(http.Hijacker)
	if !ok || cw.decided {
		return nil, nil, errors.New("hijack not supported")
	}
	cw.decided = true
	return hj.Hijack()
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (cw *compressWriter) Unwrap() http.ResponseWriter { return cw.ResponseWriter }

// compressible: a JSON answer with a body, not already encoded.
func compressible(status int, h http.Header) bool {
	if status < 200 || status == http.StatusNoContent || status == http.StatusNotModified {
		return false
	}
	if h.Get("Content-Encoding") != "" {
		return false
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	return strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "application/problem+json")
}
