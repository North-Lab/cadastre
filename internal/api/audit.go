package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/audit"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/owners"
	"github.com/North-Lab/cadastre/internal/settings"
)

const auditTag = "Audit history"

type AuditHistory struct {
	Entries []AuditEntry `json:"entries" nullable:"false" doc:"The latest first."`
	Next    uint64       `json:"next,omitempty" doc:"Send it as before to get the entries that follow. Absent when there are none."`
}

type AuditEntry struct {
	ID     uint64      `json:"id" doc:"Higher than the ID of every earlier entry."`
	Time   time.Time   `json:"time" doc:"When the node that took the request passed it on, by that node's clock."`
	Writer Owner       `json:"writer" doc:"Who sent the request. For a DNS update, the update key that signed it."`
	Route  string      `json:"route" example:"api" doc:"The way the request came in: api, dns-update for a signed DNS update, or join for a node that joined the cluster. Later versions have more routes."`
	Client string      `json:"client,omitempty" example:"192.0.2.10" doc:"The address that sent the request."`
	Action string      `json:"action" example:"replace-record-set" doc:"What the request asked for. The entry's object can be another one than the request named: delete-zone also has an entry for each record set in the zone, and replace-token one for each object whose owner got another name. replace-update-key does the same. A signed DNS update is update-record-sets. A login of the emergency admin is log-in, and one of a person is create-session."`
	Object AuditObject `json:"object" doc:"What the entry is about."`
	// Huma would describe a json.RawMessage as bytes.
	Before        map[string]any `json:"before,omitempty" doc:"The object before the change, with the fields that the API gives it except secrets and a zone's serial. A session is without its role, which follows from the identity provider's settings. Absent for a new object."`
	After         map[string]any `json:"after,omitempty" doc:"The object after the change, in the same form. Absent for a deleted object."`
	SecretChanged bool           `json:"secret_changed,omitempty" doc:"Whether the object got a new secret, which no entry shows."`
	Omitted       bool           `json:"omitted,omitempty" doc:"Whether before, after or both are absent because they are larger than 384 KiB."`
	Refused       string         `json:"refused,omitempty" doc:"Why the request was refused, because of another owner. Nothing was changed, so before and after are absent. The same refusal of the same address again within an hour has no entry."`
}

type AuditObject struct {
	Kind   string `json:"kind" example:"record-set" doc:"zone, record-set, upstream, forwarding-rule, client-access, stale-answers, audit-retention, query-log, snapshot-schedule, network, client-group, filtering-policy, default-filtering-policy, blocklist, api-token, update-key, virtual-ip, identity-provider, session, node, join-token, cluster-ca, format or, for a login, emergency-admin. Later versions have more kinds."`
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty" example:"www.home.example." doc:"The name that the object had after the change, or before its deletion."`
	ZoneID string `json:"zone_id,omitempty" doc:"The zone of a record set."`
	Type   string `json:"type,omitempty" example:"A" doc:"The type of a record set."`
}

type AuditFilter struct {
	Object     string    `query:"object" example:"www.home.example" doc:"Only entries about the object with this ID or name. A DNS name can have any spelling, and finds the record sets of every type."`
	Writer     string    `query:"writer" example:"opentofu" doc:"Only entries of the writer with this name."`
	WriterKind string    `query:"writer_kind" example:"api-token" doc:"Only entries of this kind of writer."`
	Since      time.Time `query:"since" doc:"Only entries from this time on."`
	Until      time.Time `query:"until" doc:"Only entries from before this time."`
	Before     uint64    `query:"before" minimum:"1" doc:"Only entries with a lower ID. Send the next of the previous answer to get the next page."`
	Limit      int       `query:"limit" minimum:"1" maximum:"1000" default:"100" doc:"The most entries to return."`
}

type AuditRetentionSettings struct {
	MaxAgeDays int32 `json:"max_age_days" minimum:"1" maximum:"3650" example:"90" doc:"Days after which an entry is removed."`
	MaxSizeMiB int32 `json:"max_size_mib" minimum:"1" maximum:"256" example:"32" doc:"The most space that all entries together take, in MiB. The oldest are removed to make room. Every node holds them in memory."`
}

type AuditRetention struct {
	ID string `json:"id" enum:"audit-retention" doc:"Always the same, because there is only one."`
	AuditRetentionSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who set the limits or took them over. Nobody else can change or reset them. The defaults have no owner, and anyone can replace them."`
}

func registerAudit(api huma.API, node *cluster.Node) {
	registerProtected(api, described(newOperation("list-audit-history", http.MethodGet, "/v1/audit-history", "Who changed what", auditTag),
		"One entry for each object that a request or a signed DNS update changed, for each login of the emergency admin, and for each request or update that was refused because the object, or a record set in the zone, has another owner. An entry matches when it passes every filter."),
		func(_ context.Context, in *AuditFilter) (*body[AuditHistory], error) {
			entries, more, err := node.AuditHistory(audit.Query{
				Object: in.Object, Writer: in.Writer, WriterKind: owners.Kind(in.WriterKind),
				Since: in.Since, Until: in.Until, Before: in.Before, Limit: in.Limit,
			})
			if err != nil {
				return nil, toHTTP(err)
			}
			history := AuditHistory{Entries: []AuditEntry{}}
			for _, e := range entries {
				entry, err := fromEntry(e)
				if err != nil {
					return nil, err
				}
				history.Entries = append(history.Entries, entry)
			}
			if more {
				history.Next = entries[len(entries)-1].ID
			}
			return &body[AuditHistory]{history}, nil
		})

	registerSetting(api, node, setting[AuditRetentionSettings, AuditRetention]{
		name: "audit-retention", tag: auditTag,
		get:       "How much audit history is kept",
		create:    "Set how much audit history is kept, unless it is already set",
		replace:   "Replace how much audit history is kept",
		reset:     "Keep the default amount of audit history again",
		takeOver:  "Become the owner of audit retention",
		sameAgain: "limits",
		byDefault: "By default, entries are kept for 90 days and take at most 32 MiB.",
		onReplace: "A lower limit removes entries at once.",
		operations: settingOperations{
			create: settings.CreateAuditRetention, replace: settings.ReplaceAuditRetention, reset: settings.ResetAuditRetention, takeOver: settings.TakeOverAuditRetention,
		},
		read: func(store settings.Reader) AuditRetention { return fromAuditRetention(store.AuditRetention()) },
		changeTo: func(wanted AuditRetentionSettings) settings.Change {
			return settings.Change{AuditRetention: &settings.AuditRetention{MaxAgeDays: int(wanted.MaxAgeDays), MaxSizeMiB: int(wanted.MaxSizeMiB)}}
		},
		changed: func(c settings.Change) AuditRetention { return fromAuditRetention(*c.AuditRetention) },
	})
}

func fromAuditRetention(r settings.AuditRetention) AuditRetention {
	return AuditRetention{settings.AuditRetentionID, AuditRetentionSettings{int32(r.MaxAgeDays), int32(r.MaxSizeMiB)}, fromOwner(r.Owner)}
}

func fromEntry(e audit.Entry) (AuditEntry, error) {
	entry := AuditEntry{
		ID: e.ID, Time: e.Time, Writer: Owner{string(e.Writer.Kind), e.Writer.Name}, Route: string(e.Route), Client: e.Client,
		Action: e.Action, Object: AuditObject{string(e.Object.Kind), e.Object.ID, e.Object.Name, e.Object.ZoneID, e.Object.Type},
		SecretChanged: e.SecretChanged, Omitted: e.Omitted,
	}
	if e.Refused != nil {
		entry.Refused = e.Refused.String()
	}
	for _, value := range []struct {
		from json.RawMessage
		to   *map[string]any
	}{{e.Before, &entry.Before}, {e.After, &entry.After}} {
		if value.from == nil {
			continue
		}
		if err := json.Unmarshal(value.from, value.to); err != nil {
			return AuditEntry{}, err
		}
		// The history leaves it out while it is off, or versions from before there
		// were zone transfers would keep different entries (ADR 0016).
		if _, ok := (*value.to)["zone_transfers"]; !ok && e.Object.Kind == audit.UpdateKey {
			(*value.to)["zone_transfers"] = false
		}
	}
	return entry, nil
}
