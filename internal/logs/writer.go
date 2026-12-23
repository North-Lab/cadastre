package logs

import (
	"bytes"
	"io"
	"time"

	"github.com/North-Lab/cadastre/internal/queue"
)

const waitingLines = 4096

// Writer passes lines on without making anyone wait, because whatever reads the
// node's standard error can get stuck. It loses lines while too many wait.
type Writer struct{ lines *queue.Queue[[]byte] }

func NewWriter(out io.Writer) *Writer {
	return &Writer{queue.New(waitingLines, func(line []byte) { out.Write(line) })}
}

// Write takes one whole line, as a slog.Handler writes it.
func (w *Writer) Write(line []byte) (int, error) {
	w.lines.Offer(bytes.Clone(line))
	return len(line), nil
}

// Lost returns how many lines were lost.
func (w *Writer) Lost() uint64 { return w.lines.Lost() }

// Close writes the lines that wait, but gives up after the limit.
func (w *Writer) Close(limit time.Duration) { w.lines.Close(limit) }
