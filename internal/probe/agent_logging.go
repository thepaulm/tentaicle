package probe

import (
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/pion/logging"
)

func parseAgentLogLevel(value string) (logging.LogLevel, error) {
	switch strings.ToLower(value) {
	case "error":
		return logging.LogLevelError, nil
	case "warn":
		return logging.LogLevelWarn, nil
	case "info":
		return logging.LogLevelInfo, nil
	case "debug":
		return logging.LogLevelDebug, nil
	default:
		return 0, fmt.Errorf("invalid log level %q; use error, warn, info, or debug", value)
	}
}

func agentLogPrefix(logger *log.Logger, name string) {
	logger.SetFlags(log.LstdFlags | log.Lmicroseconds | log.Lmsgprefix)
	if name != "" {
		quoted := strconv.Quote(name)
		logger.SetPrefix("[" + quoted[1:len(quoted)-1] + "] ")
	}
}

// A zero limit preserves the existing CLI and test probe diagnostics.
func diagnosticLogf(logger *log.Logger, limit, level logging.LogLevel, format string, args ...any) {
	if limit == 0 {
		logger.Printf(format, args...)
	} else if level <= limit {
		logger.Printf(strings.ToUpper(level.String())+": "+format, args...)
	}
}

type agentLoggerFactory struct {
	logger *log.Logger
	level  logging.LogLevel
}

func (f agentLoggerFactory) NewLogger(scope string) logging.LeveledLogger {
	output := agentLogOutput{logger: f.logger}
	scoped := func(level string) *log.Logger {
		return log.New(output, level+" "+scope+": ", 0)
	}
	return logging.NewDefaultLeveledLoggerForScope(scope, f.level, output).
		WithDebugLogger(scoped("DEBUG")).
		WithInfoLogger(scoped("INFO")).
		WithWarnLogger(scoped("WARN")).
		WithErrorLogger(scoped("ERROR"))
}

// Route Pion through the same logger for the timestamp, job name, and
// serialized access to the background agent's rotating log.
type agentLogOutput struct{ logger *log.Logger }

func (out agentLogOutput) Write(data []byte) (int, error) {
	if err := out.logger.Output(2, string(data)); err != nil {
		return 0, err
	}
	return len(data), nil
}
