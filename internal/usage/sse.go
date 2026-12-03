package usage

import "bytes"

// SSEFeeder splits a server-sent event stream into "data:" payloads without
// buffering the whole stream. Bytes are written as they pass through the
// proxy; fn is called with each data payload. The slice passed to fn is only
// valid for the duration of the call.
//
// Lines longer than maxLine are skipped, which bounds memory no matter what an
// upstream (or an attacker controlling an upstream) sends.
type SSEFeeder struct {
	fn       func(data []byte)
	maxLine  int
	buf      []byte
	skipping bool
}

// NewSSEFeeder returns a feeder that calls fn for every data payload.
func NewSSEFeeder(maxLine int, fn func(data []byte)) *SSEFeeder {
	if maxLine <= 0 {
		maxLine = 1 << 20
	}
	return &SSEFeeder{fn: fn, maxLine: maxLine}
}

// Write consumes the next chunk of the stream.
func (f *SSEFeeder) Write(p []byte) {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			f.appendBounded(p)
			return
		}
		f.appendBounded(p[:i])
		f.flushLine()
		p = p[i+1:]
	}
}

func (f *SSEFeeder) appendBounded(b []byte) {
	if f.skipping {
		return
	}
	if len(f.buf)+len(b) > f.maxLine {
		f.skipping = true
		f.buf = f.buf[:0]
		return
	}
	f.buf = append(f.buf, b...)
}

func (f *SSEFeeder) flushLine() {
	if !f.skipping {
		f.processLine(f.buf)
	}
	f.buf = f.buf[:0]
	f.skipping = false
}

var (
	dataPrefix = []byte("data:")
	doneMarker = []byte("[DONE]")
)

func (f *SSEFeeder) processLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if !bytes.HasPrefix(line, dataPrefix) {
		return
	}
	payload := bytes.TrimSpace(line[len(dataPrefix):])
	if len(payload) == 0 || bytes.Equal(payload, doneMarker) {
		return
	}
	f.fn(payload)
}
