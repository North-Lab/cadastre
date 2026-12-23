package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/problem"
	"github.com/North-Lab/cadastre/internal/settings"
	"github.com/North-Lab/cadastre/internal/snapshots"
)

const snapshotTag = "Snapshots"

type Snapshot struct {
	Name    string    `json:"name" example:"cadastre-dns-1-20270101T030000.000Z-scheduled.snapshot" doc:"The name of the file in the node's snapshots.directory."`
	TakenAt time.Time `json:"taken_at"`
	Reason  string    `json:"reason" example:"scheduled" doc:"scheduled or requested. Only scheduled ones are deleted to make room for new ones. Later versions have more reasons."`
	Size    int64     `json:"size_bytes"`
}

type TakenSnapshot struct {
	NodeID string `json:"node_id" doc:"The node that has the file."`
	Snapshot
}

type SnapshotList struct {
	NodeID    string     `json:"node_id" doc:"The node that answered."`
	Snapshots []Snapshot `json:"snapshots" nullable:"false" doc:"The latest first."`
	LastError string     `json:"last_error,omitempty" doc:"Why the last scheduled snapshot of this node failed. Absent if it did not."`
}

type SnapshotScheduleSettings struct {
	IntervalHours int32 `json:"interval_hours" minimum:"0" maximum:"8784" example:"24" doc:"Hours from one scheduled snapshot to the next. 0 means that none are taken."`
	Keep          int32 `json:"keep" minimum:"1" maximum:"1000" example:"7" doc:"How many scheduled snapshots each node keeps. It deletes the oldest after it has taken a new one."`
}

type SnapshotSchedule struct {
	ID string `json:"id" enum:"snapshot-schedule" doc:"Always the same, because there is only one."`
	SnapshotScheduleSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who set the schedule or took it over. Nobody else can change or reset it. The default has no owner, and anyone can replace it."`
}

func registerSnapshots(api huma.API, node *cluster.Node, keeper *snapshots.Keeper) {
	const url = "/v1/snapshots"

	registerProtected(api, described(newOperation("list-snapshots", http.MethodGet, url, "The snapshots that the node that answers has", snapshotTag, http.StatusInternalServerError),
		"Each node takes snapshots for itself, into the snapshots.directory of its bootstrap file. Only those that this node took and that are still there are in the list."),
		func(context.Context, *struct{}) (*body[SnapshotList], error) {
			all, err := keeper.List()
			if err != nil {
				return nil, snapshotError(err)
			}
			return &body[SnapshotList]{SnapshotList{node.Status().NodeID, convert(all, fromSnapshot), keeper.Status().LastError}}, nil
		})

	take := described(newOperation("take-snapshot", http.MethodPost, url, "Take a snapshot now", snapshotTag, http.StatusConflict, http.StatusInternalServerError),
		"Only the node that answers takes one, of everything that it has. The answer comes when the file is complete. No schedule deletes it. It is a conflict if the node has no snapshots.directory in its bootstrap file.")
	take.DefaultStatus = http.StatusCreated
	registerProtected(api, take,
		func(context.Context, *struct{}) (*body[TakenSnapshot], error) {
			taken, err := keeper.Take()
			if err != nil {
				return nil, snapshotError(err)
			}
			return &body[TakenSnapshot]{TakenSnapshot{node.Status().NodeID, fromSnapshot(taken)}}, nil
		})

	registerSetting(api, node, setting[SnapshotScheduleSettings, SnapshotSchedule]{
		name: "snapshot-schedule", tag: snapshotTag,
		get:       "When the nodes take snapshots by themselves",
		create:    "Set when the nodes take snapshots by themselves, unless that is already set",
		replace:   "Replace when the nodes take snapshots by themselves",
		reset:     "Go back to the default schedule",
		takeOver:  "Become the owner of the snapshot schedule",
		sameAgain: "schedule",
		byDefault: "By default, each node takes a snapshot every 24 hours and keeps 7 of them.",
		operations: settingOperations{
			create: settings.CreateSnapshotSchedule, replace: settings.ReplaceSnapshotSchedule,
			reset: settings.ResetSnapshotSchedule, takeOver: settings.TakeOverSnapshotSchedule,
		},
		read: func(store settings.Reader) SnapshotSchedule { return fromSchedule(store.SnapshotSchedule()) },
		changeTo: func(wanted SnapshotScheduleSettings) settings.Change {
			return settings.Change{SnapshotSchedule: &settings.SnapshotSchedule{IntervalHours: int(wanted.IntervalHours), Keep: int(wanted.Keep)}}
		},
		changed: func(c settings.Change) SnapshotSchedule { return fromSchedule(*c.SnapshotSchedule) },
	})
}

// snapshotError shows what is wrong with the directory, which only the operator can fix.
func snapshotError(err error) error {
	if errors.Is(err, cluster.ErrUnavailable) || errors.As(err, new(*problem.Problem)) {
		return toHTTP(err)
	}
	return huma.Error500InternalServerError("the node cannot use its snapshots.directory: " + err.Error())
}

func fromSnapshot(s snapshots.Snapshot) Snapshot {
	return Snapshot{s.Name, s.TakenAt, string(s.Reason), s.Size}
}

func fromSchedule(s settings.SnapshotSchedule) SnapshotSchedule {
	return SnapshotSchedule{settings.SnapshotScheduleID, SnapshotScheduleSettings{int32(s.IntervalHours), int32(s.Keep)}, fromOwner(s.Owner)}
}
