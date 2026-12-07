package terminal

import (
	"strconv"
	"strings"
)

const maxInputSequence = 64

// inputSequenceSize groups CSI sequences across reads. Other input is
// forwarded byte for byte, including incomplete sequences after a short wait.
func inputSequenceSize(input []byte) int {
	if input[0] != '\x1b' {
		return 1
	}
	if len(input) == 1 {
		return 0
	}
	if input[1] != '[' {
		return 1
	}
	for i := 2; i < len(input) && i < maxInputSequence; i++ {
		switch ch := input[i]; {
		case ch >= 0x40 && ch <= 0x7e:
			return i + 1
		case ch < 0x20 || ch > 0x3f:
			return i
		}
	}
	if len(input) >= maxInputSequence {
		return maxInputSequence
	}
	return 0
}

type terminalShortcuts struct {
	prefix []byte
}

func (s *terminalShortcuts) literal(out, input []byte) []byte {
	out = append(out, s.prefix...)
	s.prefix = s.prefix[:0]
	return append(out, input...)
}

func (s *terminalShortcuts) consume(out, input []byte) ([]byte, byte) {
	key, release := shortcutKey(string(input))
	if len(s.prefix) == 0 {
		if key == 0x02 && !release {
			s.prefix = append(s.prefix, input...)
			return out, 0
		}
		return append(out, input...), 0
	}
	if release && len(s.prefix)+len(input) <= maxInputSequence {
		// The terminal can report releasing B and Ctrl before the next press.
		s.prefix = append(s.prefix, input...)
		return out, 0
	}
	switch key {
	case 'd', 'r':
		s.prefix = s.prefix[:0]
		return out, key
	case 0x02:
		// A second Ctrl+B sends one literal Ctrl+B in the terminal's encoding.
		s.prefix = s.prefix[:0]
		return append(out, input...), 0
	default:
		return s.literal(out, input), 0
	}
}

func shortcutKey(input string) (key byte, release bool) {
	switch input {
	case "\x02", "\x1b[27;5;98~":
		return 0x02, false
	case "d", "r":
		return input[0], false
	}
	if !strings.HasPrefix(input, "\x1b[") || !strings.HasSuffix(input, "u") {
		return 0, false
	}
	codes, parameters, _ := strings.Cut(input[2:len(input)-1], ";")
	code, _, _ := strings.Cut(codes, ":")
	modifierEvent, _, _ := strings.Cut(parameters, ";")
	modifier, event, _ := strings.Cut(modifierEvent, ":")
	if event == "3" {
		switch code {
		case "98", "57442", "57448": // B, left Ctrl, right Ctrl
			return 0, true
		}
		return 0, false
	}
	if event != "" && event != "1" && event != "2" {
		return 0, false
	}
	mods := 0
	if modifier != "" {
		value, err := strconv.Atoi(modifier)
		if err != nil || value < 1 || value > 256 {
			return 0, false
		}
		mods = (value - 1) &^ (64 | 128) // Ignore Caps Lock and Num Lock.
	}
	switch {
	case code == "98" && mods == 4:
		return 0x02, false
	case code == "100" && mods == 0:
		return 'd', false
	case code == "114" && mods == 0:
		return 'r', false
	default:
		return 0, false
	}
}
