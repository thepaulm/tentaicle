package terminal

import (
	"strconv"
	"strings"
)

// The local terminal applies keyboard mode commands in forwarded PTY output.
// When the client disconnects, the remote app can stay running and never send
// its matching cleanup commands to this terminal.
type keyboardModes struct {
	parser    replayFilter
	sequence  [32]byte
	length    int
	main, alt keyboardStack
	altScreen string
}

type keyboardStack struct {
	pushes int
	set    bool
}

func (m *keyboardModes) observe(output []byte) {
	for _, value := range output {
		previous := m.parser.state
		m.parser.step(value)
		if previous != vtCSI || value == '\x9b' {
			m.length = 0
			continue
		}
		if m.length < len(m.sequence) {
			m.sequence[m.length] = value
			m.length++
		} else {
			m.length = len(m.sequence) + 1
		}
		if m.parser.state == vtGround && value >= 0x40 && value <= 0x7e && m.length <= len(m.sequence) {
			m.csi(string(m.sequence[:m.length]))
		}
	}
}

func (m *keyboardModes) csi(sequence string) {
	if len(sequence) < 2 {
		return
	}
	parameters, final := sequence[:len(sequence)-1], sequence[len(sequence)-1]
	if modes, ok := strings.CutPrefix(parameters, "?"); ok && (final == 'h' || final == 'l') {
		for mode := range strings.SplitSeq(modes, ";") {
			switch mode {
			case "47", "1047", "1049":
				if final == 'h' && m.altScreen == "" {
					m.altScreen = mode
				} else if final == 'l' {
					m.altScreen = ""
				}
			}
		}
		return
	}
	if final != 'u' {
		return
	}
	stack := &m.main
	if m.altScreen != "" {
		stack = &m.alt
	}
	switch parameters[0] {
	case '>':
		stack.pushes++
	case '<':
		count, _ := strconv.Atoi(parameters[1:])
		stack.pushes = max(0, stack.pushes-max(1, count))
	case '=':
		// An in-place change outside a push has no saved flags to pop.
		if stack.pushes == 0 {
			stack.set = true
		}
	}
}

func (s keyboardStack) restore() string {
	var output string
	if s.pushes != 0 {
		output = "\x1b[<" + strconv.Itoa(s.pushes) + "u"
	}
	if s.set {
		output += "\x1b[=0u"
	}
	return output
}

func (m *keyboardModes) restore() string {
	main := m.main.restore()
	if m.altScreen != "" {
		alt := m.alt.restore()
		if alt != "" || main != "" {
			return alt + "\x1b[?" + m.altScreen + "l" + main
		}
	}
	return main
}
