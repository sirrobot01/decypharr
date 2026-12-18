package manager

import (
	"io"
	"net/http"
)

// chunkTransport wraps an http.RoundTripper so that response bodies hand
// back full-sized chunks instead of whatever a single underlying read
// happens to return. TLS connections typically deliver a few KiB per read
// (one record at a time), and copy loops downstream write exactly what
// each read returns. On a FUSE mount every write is a synchronous
// round-trip, so throughput ends up ≈ chunkSize / roundTripTime; batching
// reads into 1 MiB chunks lets the same mount sustain hundreds of MiB/s.
type chunkTransport struct {
	rt http.RoundTripper
}

func (t chunkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &chunkedBody{resp.Body}
	}
	return resp, nil
}

// chunkedBody coalesces small underlying reads until the caller's buffer
// is full, so a single Read returns one large chunk whenever data is
// available. Close is delegated to the wrapped body.
type chunkedBody struct {
	io.ReadCloser
}

func (b *chunkedBody) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		m, err := b.ReadCloser.Read(p[n:])
		n += m
		if err != nil {
			return n, err
		}
		if m == 0 {
			// Underlying reader wants a retry; hand back what we have
			// rather than spinning.
			return n, nil
		}
	}
	return n, nil
}