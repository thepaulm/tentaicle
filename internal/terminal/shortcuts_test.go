package terminal

import "testing"

func TestTerminalShortcuts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    string
		output   string
		shortcut byte
	}{
		{"legacy detach", "\x02d", "", 'd'},
		{"extended prefix", "\x1b[98;5ud", "", 'd'},
		{"xterm prefix", "\x1b[27;5;98~d", "", 'd'},
		{"encoded redraw", "\x02\x1b[114;1u", "", 'r'},
		{"forward unknown chord", "\x1b[98;5u\x1b[97;2u", "\x1b[98;5u\x1b[97;2u", 0},
		{"forward arrow", "\x1b[B", "\x1b[B", 0},
		{"forward encoded d without prefix", "\x1b[100;1u", "\x1b[100;1u", 0},
		{"literal encoded prefix", "\x1b[98;5u\x1b[98;5u", "\x1b[98;5u", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys terminalShortcuts
			var output, pending []byte
			var shortcut byte
			// Feed one byte at a time to cover sequences split across input reads.
			for _, value := range []byte(tc.input) {
				pending = append(pending, value)
				if size := inputSequenceSize(pending); size != 0 {
					output, shortcut = keys.consume(output, pending[:size])
					pending = pending[size:]
				}
			}
			if len(pending) != 0 || string(output) != tc.output || shortcut != tc.shortcut {
				t.Fatalf("output %q, shortcut %q, pending %q", output, shortcut, pending)
			}
		})
	}
}
