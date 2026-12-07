package edgecache

import (
	"bytes"
	"net/http"

	"github.com/alexferl/zerohttp/httpx"
	zhcache "github.com/alexferl/zerohttp/middleware/cache"
)

// captured is a fully buffered response.
type captured struct {
	status  int
	headers http.Header
	body    []byte
	ok      bool
}

// recorder buffers responses that may be stored or inspected before they are
// sent to the client. Responses that cannot be stored are streamed straight
// through, except when bufferAll is set (revalidation, stale-if-error, and
// background refreshes).
type recorder struct {
	client    http.ResponseWriter
	max       int64
	bufferAll bool

	header http.Header // the live header map (the client's, or our own)
	base   http.Header // client headers before the request, for rollback

	status      int
	wroteHeader bool
	buffering   bool
	committed   bool
	body        bytes.Buffer
}

func newRecorder(w http.ResponseWriter, maxBytes int64, bufferAll bool) *recorder {
	r := &recorder{max: maxBytes, bufferAll: bufferAll}
	if w != nil {
		r.client = w
		r.header = w.Header()
		r.base = cloneHeader(w.Header())
	} else {
		r.header = make(http.Header)
	}
	return r
}

func (r *recorder) Header() http.Header {
	return r.header
}

func (r *recorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.status = code

	switch {
	case r.client == nil:
		// Background response: buffer everything we may need to inspect.
		r.buffering = r.bufferAll
	case r.bufferAll:
		r.buffering = true
	default:
		r.buffering = statusCandidate(code, r.header)
	}

	if !r.buffering {
		r.committed = true
		if r.client != nil {
			r.client.WriteHeader(code)
		}
	}
}

func (r *recorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.committed {
		if r.client == nil {
			return len(p), nil
		}
		return r.client.Write(p)
	}
	if !r.buffering {
		return len(p), nil
	}
	if int64(r.body.Len()+len(p)) > r.max {
		if r.client == nil {
			r.buffering = false
			r.committed = true
			return len(p), nil
		}
		r.commit()
		return r.client.Write(p)
	}
	return r.body.Write(p)
}

// Flush commits a buffered response and switches to streaming. Streaming
// responses cannot be stored.
func (r *recorder) Flush() {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.buffering && !r.committed {
		r.commit()
	}
	if flusher, ok := r.client.(http.Flusher); ok {
		flusher.Flush()
	}
}

// finish returns the buffered response, if any, and whether a response was
// already committed to the client.
func (r *recorder) finish() (captured, bool) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	if r.committed {
		return captured{}, true
	}
	if !r.buffering {
		return captured{}, false
	}
	return captured{
		status:  r.status,
		headers: cloneHeader(r.header),
		body:    bytes.Clone(r.body.Bytes()),
		ok:      true,
	}, false
}

// restoreHeaders rolls the client's header map back to its pre-request state.
// Used when a failed origin response is replaced by a stale cached one.
func (r *recorder) restoreHeaders() {
	if r.client == nil {
		return
	}
	replaceHeaders(r.client.Header(), r.base)
}

func (r *recorder) commit() {
	if r.committed {
		return
	}
	r.committed = true
	r.buffering = false
	if r.client == nil {
		r.body.Reset()
		return
	}
	r.client.WriteHeader(r.status)
	if r.body.Len() > 0 {
		_, _ = r.client.Write(r.body.Bytes())
	}
	r.body.Reset()
}

// statusCandidate reports whether a response might be stored. It is checked at
// WriteHeader time so clearly uncacheable responses can stream immediately.
func statusCandidate(status int, headers http.Header) bool {
	if len(headers.Values(httpx.HeaderSetCookie)) > 0 {
		return false
	}
	d := zhcache.ParseCacheControl(headers.Values(httpx.HeaderCacheControl))
	if d.NoStore || d.Private {
		return false
	}
	if _, star := zhcache.ParseVary(headers.Values(httpx.HeaderVary)); star {
		return false
	}
	return statusCacheable(status, d)
}
