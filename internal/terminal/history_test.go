package terminal

import (
	"bytes"
	"testing"
)

func TestHistoryFiltersQueriesAndClipboardAcrossChunks(t *testing.T) {
	source := []byte("hello ✓ Л界\r\n\x1b[6n\x1b[c\x1b[?2026$p\x1b]52;c;Y2xpcGJvYXJk\a\x1bP$qm\x1b\\\x1b_ignored\x1b\\\x9b6n\x9d52;c;ignored\x9c\x1b[31mred\x1b[0m\x1b(B end\r\n")
	want := []byte("hello ✓ Л界\r\n\x1b[31mred\x1b[0m end\r\n")
	for chunk := 1; chunk <= len(source); chunk++ {
		var h history
		for offset := 0; offset < len(source); offset += chunk {
			h.append(source[offset:min(offset+chunk, len(source))])
		}
		got, truncated := h.snapshot()
		if truncated || !bytes.Equal(got, want) {
			t.Fatalf("chunk %d produced %q", chunk, got)
		}
	}
}

func TestHistoryRetainsRedrawAndSkipsTerminalActions(t *testing.T) {
	var h history
	for _, chunk := range []string{
		"\x1b[?1049h\x1b[1;1Hfirst status\x1b[",
		"1;1H\x1b[2Ksecond status\x1b[3J\x1b[8;30;100t",
		"\x1b[?2026h\x1b[>1u\x1b[?25l\x1b[1;2;3;4;5T\x9b2J",
	} {
		h.append([]byte(chunk))
	}
	got, truncated := h.snapshot()
	want := "\x1b[?1049h\x1b[1;1Hfirst status\x1b[1;1H\x1b[2Ksecond status\x1b[2J"
	if truncated || string(got) != want {
		t.Fatalf("wrong redraw replay: %q", got)
	}
}

func TestHistoryTruncatesWholeDisplaySequences(t *testing.T) {
	var h history
	h.append([]byte("\x1b[?1049h\x1b[12;34H"))
	h.append(bytes.Repeat([]byte{'x'}, historyLimit-2))
	got, truncated := h.snapshot()
	if !truncated || !bytes.HasPrefix(got, []byte("\x1b[?1049hxx")) || bytes.Contains(got, []byte("12;34H")) {
		t.Fatalf("wrong replay start after truncation: %q", got[:min(len(got), 20)])
	}
	h.append([]byte("\x1b[?1049l"))
	h.append(bytes.Repeat([]byte{'y'}, historyLimit))
	got, truncated = h.snapshot()
	if !truncated || len(got) != historyLimit || !bytes.Equal(got, bytes.Repeat([]byte{'y'}, historyLimit)) {
		t.Fatal("truncated replay retained an obsolete alternate screen")
	}
}

func TestHistoryBoundAndParserStateSurviveOverflow(t *testing.T) {
	var h history
	block := bytes.Repeat([]byte{'a'}, 16384)
	for offset := 0; offset < historyLimit+16384; offset += len(block) {
		h.append(block)
	}
	h.append([]byte("\x1b]52;c;"))
	for range 128 {
		h.append(block)
	}
	h.append([]byte("\x1b\\END"))
	got, truncated := h.snapshot()
	if !truncated || len(got) != historyLimit || !bytes.HasSuffix(got, []byte("END")) {
		t.Fatal("bounded history did not retain final text")
	}
	if len(h.data) != historyLimit || bytes.Contains(got, []byte{0x1b}) {
		t.Fatal("history bounds or filtering failed")
	}
}

func TestHistoryTruncationDoesNotExposeUTF8ContinuationAsControl(t *testing.T) {
	var h history
	h.append([]byte("Л6n")) // The second byte of Л is the C1 CSI byte, 0x9b.
	h.append(bytes.Repeat([]byte{'x'}, historyLimit-3))
	got, truncated := h.snapshot()
	if !truncated || !bytes.HasPrefix(got, []byte("6n")) {
		t.Fatalf("replay began in the middle of a character: %x", got[:min(len(got), 8)])
	}
}
