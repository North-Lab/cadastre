package test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

const queryLog = `
resource "cadastre_query_log" "lab" {
  enabled = true
}
`

func TestTofuManagesTheQueryLog(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, queryLog)
	require := func(when string, want bool) {
		t.Helper()
		got, err := node.AdminClient().GetQueryLogWithResponse(t.Context())
		if err != nil || got.JSON200 == nil || got.JSON200.Enabled != want {
			t.Fatalf("%s, the query log is %v, %s", when, err, got.Body)
		}
	}
	tofu.Apply()
	require("after an apply", true)
	off := strings.Replace(queryLog, "true", "false", 1)
	tofu.Write(off)
	requirePlan(t, tofu, map[string]string{"cadastre_query_log.lab": "update"})
	tofu.Apply()
	require("after another apply", false)

	tofu.MustRun("state", "rm", "cadastre_query_log.lab")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating what is set: %+v", errs)
	}
	if result := tofu.Run("import", "-no-color", "cadastre_query_log.lab", "other"); result.Code == 0 || !strings.Contains(result.Stderr, "query-log") {
		t.Errorf("importing with another ID exited with %d: %s", result.Code, result.Stderr)
	}
	tofu.MustRun("import", "cadastre_query_log.lab", "query-log")
	tofu.RequireEmptyPlan()

	ctx, other := t.Context(), writer(t, node, "script")
	requireStatus(t, "taking it over", http.StatusOK, "")(other.TakeOverQueryLogWithResponse(ctx))
	requireStatus(t, "changing it", http.StatusOK, "")(other.ReplaceQueryLogWithResponse(ctx, client.QueryLogSettings{Enabled: true}))
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("changing what another owns: %+v", errs)
	}
	tofu.Write(with("takeover = true", off))
	tofu.Apply()
	require("after a takeover", false)
	tofu.Write(with("takeover = true", queryLog))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	require("after a destroy", false)
}
