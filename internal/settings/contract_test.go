package settings_test

import (
	"testing"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/replicated"
	"github.com/North-Lab/cadastre/internal/replicated/replicatedtest"
	"github.com/North-Lab/cadastre/internal/settings"
)

func TestOwnedObjects(t *testing.T) {
	t.Parallel()
	number := map[bool]int{false: 1, true: 2}
	text := map[bool]string{false: "192.0.2.1", true: "192.0.2.2"}
	// single is a setting of which there is only one.
	single := func(id string, create, replace, takeOver, reset settings.Operation, set func(change *settings.Change, second bool)) replicatedtest.Case {
		return replicatedtest.Owned[settings.Operation]{
			Kind: audit.Kind(id), ID: id, CreatedOnce: true, Create: create, Replace: replace, TakeOver: takeOver, Delete: reset,
			Change: func(operation settings.Operation, _ string, second bool) replicated.Change {
				change := settings.Change{Operation: operation}
				set(&change, second)
				return change
			},
		}
	}
	replicatedtest.Run(t, func() replicatedtest.Subject { return replicatedtest.Of(settings.NewStore(), nil) },
		replicatedtest.Owned[settings.Operation]{
			Kind: audit.Upstream, Create: settings.CreateUpstream, Replace: settings.ReplaceUpstream, TakeOver: settings.TakeOverUpstream, Delete: settings.DeleteUpstream,
			Change: func(operation settings.Operation, id string, second bool) replicated.Change {
				return settings.Change{Operation: operation, Upstream: &settings.Upstream{ID: id, Name: "u", Address: text[second]}}
			},
		},
		replicatedtest.Owned[settings.Operation]{
			Kind: audit.ForwardingRule, Create: settings.CreateForwardingRule, Replace: settings.ReplaceForwardingRule, TakeOver: settings.TakeOverForwardingRule, Delete: settings.DeleteForwardingRule,
			Needs: []replicated.Change{
				settings.Change{Operation: settings.CreateUpstream, Upstream: &settings.Upstream{ID: text[false], Name: "a", Address: text[false]}},
				settings.Change{Operation: settings.CreateUpstream, Upstream: &settings.Upstream{ID: text[true], Name: "b", Address: text[true]}},
			},
			Change: func(operation settings.Operation, id string, second bool) replicated.Change {
				return settings.Change{Operation: operation, ForwardingRule: &settings.ForwardingRule{ID: id, Domain: "ts.net", UpstreamIDs: []string{text[second]}}}
			},
		},
		single(settings.ClientAccessID, settings.CreateClientAccess, settings.ReplaceClientAccess, settings.TakeOverClientAccess, settings.ResetClientAccess,
			func(c *settings.Change, second bool) {
				c.ClientAccess = &settings.ClientAccess{AllowedRanges: []string{text[second] + "/32"}}
			}),
		single(settings.StaleAnswersID, settings.CreateStaleAnswers, settings.ReplaceStaleAnswers, settings.TakeOverStaleAnswers, settings.ResetStaleAnswers,
			func(c *settings.Change, second bool) {
				c.StaleAnswers = &settings.StaleAnswers{MaxAge: uint32(number[second])}
			}),
		single(settings.AuditRetentionID, settings.CreateAuditRetention, settings.ReplaceAuditRetention, settings.TakeOverAuditRetention, settings.ResetAuditRetention,
			func(c *settings.Change, second bool) {
				c.AuditRetention = &settings.AuditRetention{MaxAgeDays: number[second], MaxSizeMiB: 1}
			}),
		single(settings.QueryLogID, settings.CreateQueryLog, settings.ReplaceQueryLog, settings.TakeOverQueryLog, settings.ResetQueryLog,
			func(c *settings.Change, second bool) { c.QueryLog = &settings.QueryLog{Enabled: second} }),
		single(settings.SnapshotScheduleID, settings.CreateSnapshotSchedule, settings.ReplaceSnapshotSchedule, settings.TakeOverSnapshotSchedule, settings.ResetSnapshotSchedule,
			func(c *settings.Change, second bool) {
				c.SnapshotSchedule = &settings.SnapshotSchedule{IntervalHours: number[second], Keep: 1}
			}),
	)
}
