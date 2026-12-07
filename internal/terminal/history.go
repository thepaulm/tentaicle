package terminal

// History is stored only in memory. Its parser consumes the entire PTY stream,
// even while attached, so truncating the ring cannot split parser state. Replay
// is plain text: control strings and escape sequences are never re-executed.
type history struct {
	data          []byte
	start, length int
	truncated     bool
	filter        replayFilter
}

const historyLimit = 1024 * 1024

func (h *history) append(raw []byte) {
	text := h.filter.text(raw)
	if len(text) == 0 {
		return
	}
	if h.data == nil {
		h.data = make([]byte, historyLimit)
	}
	for _, value := range text {
		if h.length == len(h.data) {
			h.data[h.start] = value
			h.start = (h.start + 1) % len(h.data)
			h.truncated = true
		} else {
			h.data[(h.start+h.length)%len(h.data)] = value
			h.length++
		}
	}
}

func (h *history) snapshot() ([]byte, bool) {
	result := make([]byte, h.length)
	if h.length != 0 {
		n := copy(result, h.data[h.start:])
		copy(result[n:], h.data[:h.length-n])
	}
	// Do not start replay halfway through UTF-8. A continuation byte in the
	// C1 range could otherwise become a terminal control after truncation.
	if h.truncated {
		for len(result) > 0 && result[0] >= 0x80 && result[0] <= 0xbf {
			result = result[1:]
		}
	}
	return result, h.truncated
}

const (
	vtGround byte = iota
	vtEscape
	vtCSI
	vtString
	vtStringEscape
)

type replayFilter struct {
	state byte
	osc   bool
	utf8  int
}

func (f *replayFilter) text(data []byte) []byte {
	result := make([]byte, 0, len(data))
	for _, value := range data {
		if f.step(value) {
			result = append(result, value)
		}
	}
	return result
}

func (f *replayFilter) step(value byte) bool {
	if f.utf8 > 0 && value >= 0x80 && value <= 0xbf {
		f.utf8--
		return f.state == vtGround
	}
	f.utf8 = 0
	if value >= 0xc2 && value <= 0xdf {
		f.utf8 = 1
	} else if value >= 0xe0 && value <= 0xef {
		f.utf8 = 2
	} else if value >= 0xf0 && value <= 0xf4 {
		f.utf8 = 3
	}
	if f.state == vtString || f.state == vtStringEscape {
		if value == 0x9c || value == 0x18 || value == 0x1a || (f.osc && value == 7) || (f.state == vtStringEscape && value == '\\') {
			f.state = vtGround
			return false
		}
		if value == 0x1b {
			f.state = vtStringEscape
		} else {
			f.state = vtString
		}
		return false
	}
	if value == 0x1b {
		f.state = vtEscape
		return false
	}
	if value == 0x18 || value == 0x1a {
		f.state = vtGround
		return false
	}
	if value == 0x9b {
		f.state = vtCSI
		return false
	}
	if value == 0x9d || value == 0x90 || value == 0x98 || value == 0x9e || value == 0x9f {
		f.state = vtString
		f.osc = value == 0x9d
		return false
	}
	switch f.state {
	case vtEscape:
		switch value {
		case '[':
			f.state = vtCSI
		case ']', 'P', 'X', '^', '_':
			f.state = vtString
			f.osc = value == ']'
		default:
			if value >= 0x30 && value <= 0x7e {
				f.state = vtGround
			}
		}
	case vtCSI:
		if value >= 0x40 && value <= 0x7e {
			f.state = vtGround
		}
	default:
		return value == '\n' || value == '\r' || value == '\t' || value == '\b' || (value >= 0x20 && value != 0x7f && !(value >= 0x80 && value <= 0x9f))
	}
	return false
}
