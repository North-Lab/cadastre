package cluster

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"

	"github.com/hashicorp/go-hclog"
)

func raftLogger(log *slog.Logger) hclog.Logger {
	logger := hclog.NewInterceptLogger(&hclog.LoggerOptions{Name: "raft", Output: io.Discard, Level: hclog.Off})
	logger.RegisterSink(slogSink{log.With("component", "raft")})
	return logger
}

type slogSink struct{ log *slog.Logger }

func (s slogSink) Accept(_ string, level hclog.Level, msg string, args ...any) {
	if slices.ContainsFunc(args, isHeldBack) {
		level = hclog.Debug
	}
	s.log.Log(context.Background(), slogLevel(level), msg, args...)
}

// isHeldBack finds what Raft takes for a failure and the guard does on purpose.
func isHeldBack(arg any) bool {
	err, ok := arg.(error)
	return ok && errors.Is(err, errHeldBack)
}

func slogLevel(level hclog.Level) slog.Level {
	switch level {
	case hclog.Error:
		return slog.LevelError
	case hclog.Warn:
		return slog.LevelWarn
	case hclog.Info:
		return slog.LevelInfo
	default:
		return slog.LevelDebug
	}
}
