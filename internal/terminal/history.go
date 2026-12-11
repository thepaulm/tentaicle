package terminal

import "bytes"

// History is stored only in memory. Its parser consumes the entire PTY stream,
// even while attached. Replay retains a subset of terminal display sequences.
type history struct {
	data          []byte
	start, length int
	truncated     bool
	filter        replayFilter
	csi           [64]byte
	csiLength     int
	initialAlt    string
	position      uint64
}

const historyLimit = 1024 * 1024

func (h *history) append(raw []byte) {
	for _, value := range raw {
		previous := h.filter.state
		if h.filter.step(value) {
			h.retain([]byte{value})
		}
		if previous != vtCSI || value == '\x9b' {
			h.csiLength = 0
			continue
		}
		if h.csiLength < len(h.csi) {
			h.csi[h.csiLength] = value
			h.csiLength++
		} else {
			h.csiLength = len(h.csi) + 1
		}
		if h.filter.state == vtGround && h.csiLength <= len(h.csi) {
			sequence := h.csi[:h.csiLength]
			if safeDisplayCSI(sequence) {
				h.retain([]byte("\x1b["))
				h.retain(sequence)
			}
		}
	}
}

func safeDisplayCSI(sequence []byte) bool {
	parameters, final := sequence[:len(sequence)-1], sequence[len(sequence)-1]
	if mode := alternateScreen(parameters); mode != "" {
		return final == 'h' || final == 'l'
	}
	for _, value := range parameters {
		if (value < '0' || value > '9') && value != ';' && !(value == ':' && final == 'm') {
			return false
		}
	}
	switch final {
	case 'A', 'B', 'C', 'D', 'E', 'F', 'G', 'H', 'K', 'L', 'M', 'P', 'S', 'X', '@', '`', 'a', 'd', 'e', 'f', 'm':
		return true
	case 'T':
		// The multi-parameter form starts xterm mouse highlight tracking.
		return bytes.IndexByte(parameters, ';') < 0
	case 'J':
		switch string(parameters) {
		case "", "0", "1", "2":
			return true
		}
	case 's', 'u':
		return len(parameters) == 0
	}
	return false
}

func alternateScreen(parameters []byte) string {
	switch string(parameters) {
	case "?47", "?1047", "?1049":
		return string(parameters[1:])
	default:
		return ""
	}
}

func (h *history) retain(data []byte) {
	if h.data == nil {
		h.data = make([]byte, historyLimit)
	}
	for _, value := range data {
		if h.length == len(h.data) {
			h.discardOldest()
		}
		h.data[(h.start+h.length)%len(h.data)] = value
		h.length++
		h.position++
	}
}

func (h *history) discardOldest() {
	discard := 1
	if h.data[h.start] == '\x1b' {
		// Stored escapes are complete CSIs. Drop the whole command so its
		// parameters cannot reappear as printable text after truncation.
		var sequence [64]byte
		for i := range sequence {
			value := h.data[(h.start+2+i)%len(h.data)]
			sequence[i] = value
			if value >= 0x40 && value <= 0x7e {
				discard = i + 3
				if mode := alternateScreen(sequence[:i]); mode != "" {
					if value == 'h' {
						h.initialAlt = mode
					} else {
						h.initialAlt = ""
					}
				}
				break
			}
		}
	}
	h.start = (h.start + discard) % len(h.data)
	h.length -= discard
	h.truncated = true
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
	if h.initialAlt != "" {
		result = append([]byte("\x1b[?"+h.initialAlt+"h"), result...)
	}
	return result, h.truncated
}

// since returns the retained display stream after a previously emitted offset.
func (h *history) since(offset uint64) ([]byte, bool) {
	if offset < h.position-uint64(h.length) {
		return h.snapshot()
	}
	count := int(h.position - offset)
	data := make([]byte, count)
	if count != 0 {
		start := (h.start + h.length - count) % len(h.data)
		n := copy(data, h.data[start:])
		copy(data[n:], h.data[:count-n])
	}
	// A live frame can end midway through a UTF-8 character. After
	// aborting the old terminal control state, skip any orphaned continuation.
	for len(data) > 0 && data[0] >= 0x80 && data[0] <= 0xbf {
		data = data[1:]
	}
	return data, false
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
