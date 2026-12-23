package harness

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// Scrape returns the metrics as the endpoint writes them.
func (n *Node) Scrape() string {
	n.t.Helper()
	response, err := n.HTTPClient().Get("http://" + n.MetricsAddresses[0] + "/metrics")
	if err != nil {
		n.t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		n.t.Fatalf("the metrics answered %s: %v, %s", response.Status, err, body)
	}
	return string(body)
}

// Metric returns the value of a series, which is written as the endpoint does.
func Metric(t testing.TB, scraped, series string) (value float64, found bool) {
	t.Helper()
	for line := range strings.Lines(scraped) {
		if text, ok := strings.CutPrefix(line, series+" "); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil {
				t.Fatal(err)
			}
			return value, true
		}
	}
	return 0, false
}
