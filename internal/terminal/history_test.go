package terminal

import (
	"bytes"
	"testing"
)

func TestHistoryFiltersQueriesAndClipboardAcrossChunks(t *testing.T) {
	source := []byte("hello ✓ Л界\r\n\x1b[6n\x1b[c\x1b[?2026$p\x1b]52;c;Y2xpcGJvYXJk\a\x1bP$qm\x1b\\\x1b_ignored\x1b\\\x9b6n\x9d52;c;ignored\x9c\x1b[31mred\x1b[0m\x1b(B end\r\n")
	want := []byte("hello ✓ Л界\r\nred end\r\n")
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
