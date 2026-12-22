package probe

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/pion/logging"
)

func TestAgentLogLevelAndName(t *testing.T) {
	for _, tc := range []struct {
		level string
		want  []string
	}{
		{"error", []string{"ERROR ice: failed"}},
		{"warn", []string{"WARN: disconnected", "WARN ice: timeout", "ERROR ice: failed"}},
		{"debug", []string{"DEBUG: gathered candidate", "WARN: disconnected", "DEBUG ice: gathering", "WARN ice: timeout", "ERROR ice: failed"}},
	} {
		t.Run(tc.level, func(t *testing.T) {
			level, err := parseAgentLogLevel(tc.level)
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			logger := log.New(&output, "", 0)
			agentLogPrefix(logger, "office-pc")
			diagnosticLogf(logger, level, logging.LogLevelDebug, "gathered candidate")
			diagnosticLogf(logger, level, logging.LogLevelWarn, "disconnected")
			pion := (agentLoggerFactory{logger: logger, level: level}).NewLogger("ice")
			pion.Debug("gathering")
			pion.Warn("timeout")
			pion.Error("failed")
			lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
			if len(lines) != len(tc.want) {
				t.Fatalf("got %q, want %v after timestamp and agent name", lines, tc.want)
			}
			for i, line := range lines {
				stamp, message, ok := strings.Cut(line, " [office-pc] ")
				if !ok || message != tc.want[i] {
					t.Fatalf("line %q, want timestamp followed by [office-pc] %s", line, tc.want[i])
				}
				if _, err := time.Parse("2006/01/02 15:04:05.000000", stamp); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
