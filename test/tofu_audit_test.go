package test

import (
	"strings"
	"testing"

	"github.com/North-Lab/cadastre/internal/client"
	"github.com/North-Lab/cadastre/internal/harness"
)

const retention = `
resource "cadastre_audit_retention" "lab" {
  max_age_days = 30
  max_size_mib = 8
}
`

func auditRetention(t *testing.T, node *harness.Node) client.AuditRetention {
	t.Helper()
	response, err := node.AdminClient().GetAuditRetentionWithResponse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if response.JSON200 == nil {
		t.Fatalf("reading audit retention answered %s: %s", response.Status(), response.Body)
	}
	return *response.JSON200
}

func TestTofuManagesAuditRetention(t *testing.T) {
	t.Parallel()
	node, tofu := startWithTofu(t, retention)
	require := func(when string, days, size int32) {
		t.Helper()
		if got := auditRetention(t, node); got.MaxAgeDays != days || got.MaxSizeMib != size {
			t.Errorf("%s audit retention is %s, want %d days and %d MiB", when, describe(got), days, size)
		}
	}
	require("at first", 90, 32)
	tofu.Apply()
	require("after an apply", 30, 8)
	tofu.Write(strings.Replace(retention, "30", "60", 1))
	requirePlan(t, tofu, map[string]string{"cadastre_audit_retention.lab": "update"})
	tofu.Apply()
	require("after a change", 60, 8)

	tofu.Write(strings.Replace(retention, "30", "0", 1))
	if errs := tofu.Refused("plan"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "from 1 to 3650") || !strings.HasPrefix(strings.TrimSpace(errs[0].Snippet.Code), "max_age_days ") {
		t.Errorf("an age of no days: %+v", errs)
	}

	tofu.Write(retention)
	tofu.MustRun("state", "rm", "cadastre_audit_retention.lab")
	if errs := tofu.Refused("apply", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "import") {
		t.Errorf("replacing limits that something else set: %+v", errs)
	}
	tofu.MustRun("import", "cadastre_audit_retention.lab", "audit-retention")
	tofu.Apply()
	require("after an import", 30, 8)

	other := node.Client(harness.WithToken(createToken(t, node, "other", "admin", inAnHour()).Value))
	requireStatus(t, "taking audit retention over", 200, "")(other.TakeOverAuditRetentionWithResponse(t.Context()))
	if errs := tofu.Refused("destroy", "-auto-approve"); len(errs) != 1 || !strings.Contains(errs[0].Detail, "takeover = true") {
		t.Errorf("resetting another's limits: %+v", errs)
	}
	tofu.Write(with("takeover = true", retention))
	tofu.Apply()
	tofu.MustRun("destroy", "-auto-approve")
	require("after a destroy", 90, 32)
}
