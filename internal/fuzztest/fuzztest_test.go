package fuzztest_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/North-Lab/cadastre/internal/fuzztest"
)

type report struct {
	testing.TB
	failures int
}

func (*report) Helper()                 {}
func (r *report) Errorf(string, ...any) { r.failures++ }

func TestOnlyErrorsAreReportedAndOnlyOnce(t *testing.T) {
	t.Parallel()
	errors := fuzztest.NewErrors()
	log := errors.Log()
	log.Info("fine")
	log.Warn("an upstream is out of use")
	var got report
	if errors.Check(&got); got.failures != 0 {
		t.Errorf("%d failures without an error", got.failures)
	}
	log.With("a", 1).WithGroup("g").Error("a DNS message failed", "error", "it panicked")
	if errors.Check(&got); got.failures != 1 {
		t.Errorf("%d failures after one error", got.failures)
	}
	if errors.Check(&got); got.failures != 1 {
		t.Error("an error is reported twice")
	}
	select {
	case <-errors.Logged:
		t.Error("an error that was reported is still announced")
	default:
	}
}

func TestPanicInARequestOverHTTPIsReported(t *testing.T) {
	t.Parallel()
	errors := fuzztest.NewErrors()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("a mistake") }))
	server.Config.ErrorLog = slog.NewLogLogger(errors.Log().Handler(), slog.LevelInfo)
	server.Start()
	defer server.Close()
	if response, err := server.Client().Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("the request was answered")
	}
	var got report
	if errors.Check(&got); got.failures != 1 {
		t.Errorf("%d failures after a panic", got.failures)
	}
}

const inputVariable = "CADASTRE_TEST_INPUT"

// TestInputInAnotherProcess does nothing by itself: TestOnlyAHangEndsTheProcess runs it.
func TestInputInAnotherProcess(t *testing.T) {
	const limit = 200 * time.Millisecond
	switch os.Getenv(inputVariable) {
	case "hangs":
		fuzztest.EndAfter(t, limit)
		time.Sleep(time.Minute)
	case "ends":
		t.Run("input", func(t *testing.T) { fuzztest.EndAfter(t, limit) })
		time.Sleep(3 * limit)
	default:
		t.Skip("it is for another test")
	}
}

func TestOnlyAHangEndsTheProcess(t *testing.T) {
	t.Parallel()
	for input, hangs := range map[string]bool{"hangs": true, "ends": false} {
		process := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInputInAnotherProcess$")
		process.Env = append(os.Environ(), inputVariable+"="+input)
		output, err := process.CombinedOutput()
		if (err != nil) != hangs || strings.Contains(string(output), "an input hangs") != hangs {
			t.Errorf("an input that %s: %v\n%s", input, err, output)
		}
	}
}

type node struct {
	text  string
	list  []string
	next  *node
	other any
}

// It is not parallel, because it measures the memory of the whole process.
func TestHeldIsWhatTheRuntimeCounts(t *testing.T) {
	build := func(i int) *node {
		text := strings.Repeat("x", 40+i%8)
		n := &node{text: text, list: []string{text, strings.Repeat("y", 300)}, other: &node{text: strings.Repeat("z", 5000)}}
		n.next = &node{next: n}
		return n
	}
	kept := make([]*node, 2000)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := range kept {
		kept[i] = build(i)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	taken, held := int(after.HeapAlloc)-int(before.HeapAlloc), 0
	for _, n := range kept {
		held += fuzztest.Held(n)
	}
	if held < taken*95/100 || held > taken*105/100 {
		t.Errorf("Held says %d bytes, and the runtime %d", held, taken)
	}
	runtime.KeepAlive(kept)
}
