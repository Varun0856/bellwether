package gateway

import (
	"bytes"
	"io"
	"strings"
	"sync"

	"github.com/Varun0856/bellwether/internal/usage"
)

const (
	maxJSONBuffer = 2 << 20 // largest non-streaming body we read usage from
	maxSSELine    = 1 << 20
)

type bodyMode int

const (
	modeIgnore bodyMode = iota
	modeJSON
	modeSSE
)

func modeFor(contentType string) bodyMode {
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "text/event-stream"):
		return modeSSE
	case strings.Contains(ct, "json"):
		return modeJSON
	}
	return modeIgnore
}

// observation is what an observer learned once the body finished or was closed.
type observation struct {
	usage     usage.Usage
	errorType string
	truncated bool
	aborted   bool
	bytes     int64
}

// observer wraps a response body. Bytes pass through unchanged and unbuffered
// (apart from a bounded copy for JSON); it only watches. It never alters data,
// never returns an error of its own, and reports exactly once.
type observer struct {
	rc      io.ReadCloser
	mode    bodyMode
	status  int
	parser  *usage.Parser
	sse     *usage.SSEFeeder
	buf     bytes.Buffer
	overrun bool
	n       int64
	sawEOF  bool
	once    sync.Once
	done    func(observation)
}

func newObserver(rc io.ReadCloser, mode bodyMode, status int, p usage.Provider, done func(observation)) *observer {
	o := &observer{rc: rc, mode: mode, status: status, parser: usage.NewParser(p), done: done}
	if mode == modeSSE {
		o.sse = usage.NewSSEFeeder(maxSSELine, o.parser.Feed)
	}
	return o
}

func (o *observer) Read(p []byte) (int, error) {
	n, err := o.rc.Read(p)
	if n > 0 {
		o.n += int64(n)
		o.observe(p[:n])
	}
	if err == io.EOF {
		o.sawEOF = true
		o.finish()
	} else if err != nil {
		o.finish()
	}
	return n, err
}

func (o *observer) Close() error {
	err := o.rc.Close()
	o.finish()
	return err
}

func (o *observer) observe(b []byte) {
	defer func() { _ = recover() }() // observing must never break the response
	switch o.mode {
	case modeSSE:
		o.sse.Write(b)
	case modeJSON:
		if o.overrun {
			return
		}
		if o.buf.Len()+len(b) > maxJSONBuffer {
			o.overrun = true
			o.buf.Reset()
			return
		}
		o.buf.Write(b)
	}
}

func (o *observer) finish() {
	o.once.Do(func() {
		defer func() { _ = recover() }()
		obs := observation{aborted: !o.sawEOF, bytes: o.n, truncated: o.overrun}
		if o.mode == modeJSON && !o.overrun {
			o.parser.Feed(o.buf.Bytes())
			if o.status >= 400 {
				obs.errorType = usage.ErrorType(o.buf.Bytes())
			}
		}
		obs.usage = o.parser.Result()
		o.done(obs)
	})
}
