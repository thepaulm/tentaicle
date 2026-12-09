package terminal

import "testing"

func TestKeyboardModeRestoration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		output  string
		restore string
	}{
		{"plain text", "plain output", ""},
		{"unclosed push", "\x1b[>3u", "\x1b[<1u"},
		{"balanced stack", "\x1b[>3u\x1b[>1u\x1b[<2u", ""},
		{"nested push", "\x1b[>3u\x1b[>1u", "\x1b[<2u"},
		{"direct flags", "\x1b[=3u", "\x1b[=0u"},
		{"alternate screen", "\x1b[>1u\x1b[?1049h\x1b[>3u", "\x1b[<1u\x1b[?1049l\x1b[<1u"},
		{"alternate screen without keyboard changes", "\x1b[?1049h", "\x1b[?1049l"},
		{"cleaned alternate screen", "\x1b[?1049h\x1b[>3u\x1b[<u\x1b[?1049l", ""},
		{"control string", "\x1b]0;title\x1b[>3u\a", ""},
		{"query only", "\x1b[?u", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keyboard keyboardModes
			for i := range len(tc.output) {
				keyboard.observe([]byte(tc.output[i : i+1]))
			}
			if got := keyboard.restore(); got != tc.restore {
				t.Fatalf("restore = %q, want %q", got, tc.restore)
			}
		})
	}
}
