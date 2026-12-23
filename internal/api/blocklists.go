package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/blocklists"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/filtering"
)

const blocklistTag = "Blocklists"

type BlocklistSettings struct {
	Name string `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"ads" doc:"What people call the blocklist. No other blocklist has it."`
	URL  string `json:"url" example:"https://lists.example.com/ads.txt" doc:"Where each node downloads the list, over https or http. Another URL makes it another list: the last good copy stays in use until the new list is there, however small that is."`
}

type Blocklist struct {
	ID string `json:"id" doc:"Never changes."`
	BlocklistSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the blocklist or took it over. Nobody else can change or delete it."`
}

type BlocklistList struct {
	Blocklists []Blocklist `json:"blocklists" nullable:"false"`
}

type BlocklistPath struct {
	BlocklistID string `path:"blocklist_id"`
}

// BlocklistStatus has pointers for what is absent until there is a last good copy or a check.
type BlocklistStatus struct {
	BlocklistID  string     `json:"blocklist_id"`
	Name         string     `json:"name"`
	Version      string     `json:"version,omitempty" doc:"The SHA-256 of the file that the last good copy is from, so nodes with the same version have the same list. Absent while the node has none, and then the list blocks nothing."`
	Domains      int        `json:"domains" doc:"How many different domains the last good copy has."`
	SkippedLines int        `json:"skipped_lines" doc:"How many lines of the last good copy are not supported."`
	DownloadedAt *time.Time `json:"downloaded_at,omitempty" doc:"When the node downloaded the last good copy."`
	CheckedAt    *time.Time `json:"checked_at,omitempty" doc:"When the node last asked for a new version. Absent until the first time since it started."`
	LastError    string     `json:"last_error,omitempty" doc:"Why the last check failed. Absent if it did not. The last good copy stays in use."`
}

type BlocklistStatusList struct {
	NodeID     string            `json:"node_id" doc:"The node that answered."`
	Blocklists []BlocklistStatus `json:"blocklists" nullable:"false"`
}

func registerBlocklists(api huma.API, node *cluster.Node, keeper *blocklists.Keeper) {
	const (
		listsURL    = "/v1/blocklists"
		listURL     = listsURL + "/{blocklist_id}"
		takeoverURL = listURL + "/takeover"
		downloadURL = listURL + "/download"
	)
	change := func(ctx context.Context, operation filtering.Operation, id string, wanted BlocklistSettings) (*body[Blocklist], error) {
		return changeWith(ctx, node.ChangeFiltering, filtering.Change{Operation: operation, Blocklist: &filtering.Blocklist{ID: id, Name: wanted.Name, URL: wanted.URL}},
			func(c filtering.Change) Blocklist { return fromBlocklist(*c.Blocklist) })
	}

	registerProtected(api, newOperation("list-blocklists", http.MethodGet, listsURL, "Every blocklist", blocklistTag),
		func(context.Context, *struct{}) (*body[BlocklistList], error) {
			return readFrom(node.Filtering, func(store filtering.Reader) (BlocklistList, error) {
				return BlocklistList{convert(store.Blocklists(), fromBlocklist)}, nil
			})
		})

	registerProtected(api, creation[Blocklist](api, newOperation("create-blocklist", http.MethodPost, listsURL, "Subscribe to a blocklist", blocklistTag, http.StatusConflict)),
		func(ctx context.Context, in *body[BlocklistSettings]) (*created[Blocklist], error) {
			id := cluster.NewID()
			list, err := change(ctx, filtering.CreateBlocklist, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[Blocklist]{creationStatus(id, list.Body.ID), list.Body}, nil
		})

	registerProtected(api, newOperation("get-blocklist", http.MethodGet, listURL, "One blocklist", blocklistTag, http.StatusNotFound),
		func(_ context.Context, in *BlocklistPath) (*body[Blocklist], error) {
			return readFrom(node.Filtering, func(store filtering.Reader) (Blocklist, error) {
				list, err := store.Blocklist(in.BlocklistID)
				return fromBlocklist(list), err
			})
		})

	registerProtected(api, newOperation("replace-blocklist", http.MethodPut, listURL, "Replace a blocklist's settings", blocklistTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *struct {
			BlocklistPath
			Body BlocklistSettings
		}) (*body[Blocklist], error) {
			return change(ctx, filtering.ReplaceBlocklist, in.BlocklistID, in.Body)
		})

	registerProtected(api, described(newOperation("delete-blocklist", http.MethodDelete, listURL, "Unsubscribe from a blocklist", blocklistTag, http.StatusNotFound, http.StatusConflict),
		"It is a conflict while a filtering policy has the blocklist."),
		func(ctx context.Context, in *BlocklistPath) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeFiltering, filtering.Change{Operation: filtering.DeleteBlocklist, Blocklist: &filtering.Blocklist{ID: in.BlocklistID}})
		})

	registerProtected(api, described(newOperation("take-over-blocklist", http.MethodPost, takeoverURL, "Become a blocklist's owner", blocklistTag, http.StatusNotFound), takeoverText),
		func(ctx context.Context, in *BlocklistPath) (*body[Blocklist], error) {
			return change(ctx, filtering.TakeOverBlocklist, in.BlocklistID, BlocklistSettings{})
		})

	registerProtected(api, described(newOperation("list-blocklist-statuses", http.MethodGet, "/v1/blocklist-status", "What the node that answers has of every blocklist", blocklistTag),
		"Each node downloads the blocklists for itself, so nodes can have different versions for a while."),
		func(context.Context, *struct{}) (*body[BlocklistStatusList], error) {
			return readFrom(node.Filtering, func(store filtering.Reader) (BlocklistStatusList, error) {
				return BlocklistStatusList{node.Status().NodeID, convert(store.Blocklists(), statusFrom(keeper))}, nil
			})
		})

	registerProtected(api, described(newOperation("download-blocklist", http.MethodPost, downloadURL, "Download a new version of a blocklist now, if there is one", blocklistTag, http.StatusNotFound),
		"Only the node that answers does it. The answer comes when it is done, and `last_error` says whether it failed."),
		func(ctx context.Context, in *BlocklistPath) (*body[BlocklistStatus], error) {
			store, err := node.Filtering()
			if err != nil {
				return nil, toHTTP(err)
			}
			list, err := store.Blocklist(in.BlocklistID)
			if err != nil {
				return nil, toHTTP(err)
			}
			err = keeper.Update(ctx, list.ID)
			if errors.Is(err, blocklists.ErrStopped) {
				return nil, huma.Error503ServiceUnavailable(err.Error())
			}
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[BlocklistStatus]{statusFrom(keeper)(list)}, nil
		})
}

func fromBlocklist(b filtering.Blocklist) Blocklist {
	return Blocklist{b.ID, BlocklistSettings{b.Name, b.URL}, fromOwner(b.Owner)}
}

func statusFrom(keeper *blocklists.Keeper) func(filtering.Blocklist) BlocklistStatus {
	return func(b filtering.Blocklist) BlocklistStatus {
		s := keeper.Status(b)
		return BlocklistStatus{b.ID, b.Name, s.SHA256, s.DomainCount, s.SkippedLines, unlessZero(s.DownloadedAt), unlessZero(s.CheckedAt), s.LastError}
	}
}

func unlessZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC().Truncate(time.Second)
	return &t
}
