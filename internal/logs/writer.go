package logs

import (
	"bytes"
	"io"
	"sync/atomic"
	"time"
)

const waitingLines = 4096

// Writer passes lines on without making anyone wait, because whatever reads the
// node's standard error can get stuck. It loses lines while too many wait.
type Writer struct {
	lines   chan []byte
	lost    atomic.Uint64
	closing chan struct{}
	closed  chan struct{}
}

func NewWriter(out io.Writer) *Writer {
	w := &Writer{lines: make(chan []byte, waitingLines), closing: make(chan struct{}), closed: make(chan struct{})}
	go w.pass(out)
	return w
}

// Write takes one whole line, as a slog.Handler writes it.
func (w *Writer) Write(line []byte) (int, error) {
	select {
	case w.lines <- bytes.Clone(line):
	default:
		w.lost.Add(1)
	}
	return len(line), nil
}

// Lost returns how many lines were lost.
func (w *Writer) Lost() uint64 { return w.lost.Load() }

func (w *Writer) pass(out io.Writer) {
	defer close(w.closed)
	for {
		select {
		case line := <-w.lines:
			out.Write(line)
		case <-w.closing:
			for {
				select {
				case line := <-w.lines:
					out.Write(line)
				default:
					return
				}
			}
		}
	}
}

// Close writes the lines that wait, but gives up after the limit.
func (w *Writer) Close(limit time.Duration) {
	close(w.closing)
	select {
	case <-w.closed:
	case <-time.After(limit):
	}
}
