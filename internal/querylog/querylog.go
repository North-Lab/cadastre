// Package querylog writes a line for each query that the node answered.
package querylog

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/North-Lab/cadastre/internal/events"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/wire"
)

// Start writes the queries of the stream to out while the settings say so. It
// writes itself and not through the node's log, so that a query log that is too
// slow loses events and not the lines of that log.
func Start(stream *events.Stream, settings settings.Reader, out io.Writer) {
	handler := slog.NewJSONHandler(out, nil)
	wants := func(e events.Event) bool {
		_, isAnswered := e.(wire.Answered)
		return isAnswered && settings.QueryLog().Enabled
	}
	stream.Consume("query-log", wants, func(e events.Event) {
		handler.Handle(context.Background(), record(e.(wire.Answered)))
	})
}

func record(a wire.Answered) slog.Record {
	r := slog.NewRecord(a.Received, slog.LevelInfo, "query", 0)
	if a.Client.IsValid() {
		r.AddAttrs(slog.String("client", a.Client.Unmap().String()))
	}
	if a.Name != "" {
		r.AddAttrs(slog.String("name", string(a.Name)), slog.String("type", a.Type.String()))
	}
	r.AddAttrs(
		slog.String("result", a.Code.String()),
		slog.String("reason", string(a.Reason)),
		slog.Float64("duration_ms", float64(a.Took)/float64(time.Millisecond)),
	)
	return r
}
