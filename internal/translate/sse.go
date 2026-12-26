package translate

import (
	"bytes"
)

// sseEvent is one server-sent event: its name, when it has one, and its
// data.
type sseEvent struct {
	name string
	data []byte
}

// sseReader cuts a byte stream into server-sent events, however the bytes
// arrive. Lines may end in LF or CRLF.
type sseReader struct {
	pending    []byte // an unfinished line
	scanned    int    // how much of pending is known to hold no line end
	name       string
	data       []byte
	hasData    bool
	eventBytes int // completed lines since the last dispatch, for bounded reads
}

// feed adds p to the stream and returns the events it completes.
func (r *sseReader) feed(p []byte) []sseEvent {
	events, _ := r.feedBounded(p, 0)
	return events
}

// feedBounded counts wire bytes through the blank line between events.
// A zero limit leaves the translator's normal reads unrestricted.
func (r *sseReader) feedBounded(p []byte, limit int) ([]sseEvent, bool) {
	var events []sseEvent
	r.pending = append(r.pending, p...)
	for {
		end := bytes.IndexByte(r.pending[r.scanned:], '\n')
		if end < 0 {
			// Remember how far the search got, so a long line that arrives
			// in small pieces is not searched from its start each time.
			r.scanned = len(r.pending)
			return events, limit == 0 || len(r.pending) <= limit-r.eventBytes
		}
		end += r.scanned
		line := bytes.TrimSuffix(r.pending[:end], []byte("\r"))
		if limit > 0 {
			if end+1 > limit-r.eventBytes {
				return nil, false
			}
			r.eventBytes += end + 1
			if len(line) == 0 {
				r.eventBytes = 0
			}
		}
		if ev, ok := r.line(line); ok {
			events = append(events, ev)
		}
		r.pending, r.scanned = r.pending[end+1:], 0
	}
}

// flush returns the event the stream ended in the middle of, if any: a
// stream's last event is not always followed by a blank line.
func (r *sseReader) flush() []sseEvent {
	var events []sseEvent
	if len(r.pending) > 0 {
		if ev, ok := r.line(bytes.TrimSuffix(r.pending, []byte("\r"))); ok {
			events = append(events, ev)
		}
		r.pending, r.scanned = nil, 0
	}
	if ev, ok := r.line(nil); ok {
		events = append(events, ev)
	}
	return events
}

// line takes one line of the stream. A blank line ends the event.
func (r *sseReader) line(line []byte) (sseEvent, bool) {
	if len(line) == 0 {
		ev := sseEvent{name: r.name, data: r.data}
		ok := r.hasData
		r.name, r.data, r.hasData = "", nil, false
		return ev, ok
	}
	field, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(field) {
	case "event":
		r.name = string(value)
	case "data":
		if r.hasData {
			r.data = append(r.data, '\n')
		}
		r.data = append(r.data, value...)
		r.hasData = true
	}
	// A line that starts with ":" is a comment; other fields are not used.
	return sseEvent{}, false
}

// writeEvent appends one event to buf. name may be empty.
func writeEvent(buf *bytes.Buffer, name string, data []byte) {
	if name != "" {
		buf.WriteString("event: ")
		buf.WriteString(name)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
}

// VisitSSEData passes complete event payloads to visit in wire order.
func VisitSSEData(body []byte, visit func([]byte)) {
	var reader sseReader
	for len(body) > 0 {
		n := min(len(body), 32768)
		for _, event := range reader.feed(body[:n]) {
			visit(event.data)
		}
		body = body[n:]
	}
	for _, event := range reader.flush() {
		visit(event.data)
	}
}
