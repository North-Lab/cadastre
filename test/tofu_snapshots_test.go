package test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
)

const schedule = `
resource "cadastre_snapshot_schedule" "lab" {
  interval_hours = 12
  keep           = 14
}
`

func TestTofuManagesTheSnapshotSchedule(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, schedule)
	require := func(when string, hours, keep int32) {
		t.Helper()
		if got := snapshotSchedule(t, node); got.IntervalHours != hours || got.Keep != keep {
			t.Errorf("%s the schedule is %s, want every %d hours and %d kept", when, describe(got), hours, keep)
		}
	}
	tofu.Apply()
	require("after an apply", 12, 14)
	off := strings.Replace(schedule, "12", "0", 1)
	tofu.Write(off)
	requirePlan(t, tofu, map[string]string{"cadastre_snapshot_schedule.lab": "update"})
	tofu.Apply()
	require("after a change", 0, 14)

	tofu.Write(strings.Replace(schedule, "14", "0", 1))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "from 1 to 1000") || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "keep ") {
		t.Errorf("keeping none: %+v", errs)
	}

	tofu.Write(off)
	tofu.MustRun("state", "rm", "cadastre_snapshot_schedule.lab")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("creating what is set: %+v", errs)
	}
	tofu.MustRun("import", "cadastre_snapshot_schedule.lab", "snapshot-schedule")
	tofu.RequireEmptyPlan()

	ctx, other := t.Context(), writer(t, node, "script")
	requireStatus(t, "taking it over", http.StatusOK, "")(other.TakeOverSnapshotScheduleWithResponse(ctx))
	requireStatus(t, "changing it", http.StatusOK, "")(other.ReplaceSnapshotScheduleWithResponse(ctx, client.SnapshotScheduleSettings{IntervalHours: 1, Keep: 1}))
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("changing what another owns: %+v", errs)
	}
	tofu.Write(with("takeover = true", off))
	tofu.Apply()
	require("after a takeover", 0, 14)
	tofu.MustRun("destroy", "-auto-approve")
	require("after a destroy", 24, 7)
}
