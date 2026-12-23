package logs

import (
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestWriterLosesLinesWhileNobodyReadsThem(t *testing.T) {
	t.Parallel()
	reader, pipe := io.Pipe()
	w := NewWriter(pipe)
	const written = 3 * waitingLines
	line := []byte("line 0\n")
	w.Write(line)
	copy(line, "reused")
	for range written - 1 {
		w.Write([]byte("later\n"))
	}
	lost := w.Lost()
	if lost == 0 || lost > written-waitingLines {
		t.Errorf("%d of %d lines were lost", lost, written)
	}

	read := make(chan string)
	go func() {
		all, _ := io.ReadAll(reader)
		read <- string(all)
	}()
	w.Close(time.Minute)
	pipe.Close()
	got := <-read
	if !strings.HasPrefix(got, "line 0\n") || strings.Count(got, "\n") != written-int(lost) {
		t.Errorf("%d lines arrived, want %d, and they start with %q", strings.Count(got, "\n"), written-int(lost), fmt.Sprintf("%.20s", got))
	}
}

func TestClosingAStuckWriterEnds(t *testing.T) {
	t.Parallel()
	_, pipe := io.Pipe()
	w := NewWriter(pipe)
	w.Write([]byte("x\n"))
	w.Close(time.Millisecond)
}
