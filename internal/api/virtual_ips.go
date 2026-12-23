package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/virtualips"
	"github.com/North-Lab/cadastre/internal/vrrp"
)

const virtualIPsTag = "Virtual IPs"

type VirtualIPSettings struct {
	Name            string   `json:"name" minLength:"1" maxLength:"63" pattern:"^[A-Za-z0-9._-]+$" patternDescription:"letters, digits, dots, hyphens and underscores" example:"lan" doc:"What people call the virtual IP. No other virtual IP has it."`
	Address         string   `json:"address" example:"192.0.2.53" doc:"The IPv4 or IPv6 address that clients use for DNS. No machine may have it as an address of its own."`
	VirtualRouterID int      `json:"virtual_router_id" minimum:"1" maximum:"255" example:"53" doc:"The number that tells this virtual IP from everything else on the network segment that uses VRRP, such as routers and keepalived. An IPv4 and an IPv6 address can have the same one."`
	NodeAddresses   []string `json:"node_addresses" required:"false" nullable:"false" maxItems:"32" example:"[\"192.0.2.1\",\"192.0.2.2\",\"192.0.2.3\"]" doc:"The own address of every node, for a network that does not carry multicast. Without any, the nodes find each other by multicast."`
	PreferredNodes  []string `json:"preferred_nodes" required:"false" nullable:"false" maxItems:"10" example:"[\"dns-1\"]" doc:"The IDs of the nodes that should hold the address, the most preferred first. Without any, it stays where it is until its holder stops."`
	TakeBackAfter   int      `json:"take_back_after" required:"false" minimum:"1" maximum:"86400" default:"300" doc:"How many seconds a more preferred node must have worked without a fault before it takes the address from another one that works."`
}

type VirtualIP struct {
	ID string `json:"id" doc:"Never changes."`
	VirtualIPSettings
	Owner *Owner `json:"owner,omitempty" doc:"Who created the virtual IP or took it over. Nobody else can change or delete it."`
}

type VirtualIPList struct {
	VirtualIPs []VirtualIP `json:"virtual_ips" nullable:"false"`
}

type VirtualIPPath struct {
	VirtualIPID string `path:"virtual_ip_id"`
}

type VirtualIPStatus struct {
	ID      string `json:"id" doc:"The virtual IP's ID."`
	Name    string `json:"name"`
	State   string `json:"state" enum:"holding,ready,unable" doc:"Whether this node holds the address, would take it if its holder stopped, or cannot take it."`
	Problem string `json:"problem,omitempty" doc:"Why the node cannot take the address, or why every other node that can comes before it."`
}

type VirtualIPStatusList struct {
	NodeID     string            `json:"node_id" doc:"The node that answered."`
	VirtualIPs []VirtualIPStatus `json:"virtual_ips" nullable:"false"`
}

func registerVirtualIPs(api huma.API, node *cluster.Node, manager *vrrp.Manager) {
	const (
		virtualIPsURL = "/v1/virtual-ips"
		virtualIPURL  = virtualIPsURL + "/{virtual_ip_id}"
		takeoverURL   = virtualIPURL + "/takeover"
	)
	change := func(ctx context.Context, operation virtualips.Operation, id string, wanted VirtualIPSettings) (*body[VirtualIP], error) {
		return changeWith(ctx, node.ChangeVirtualIPs, virtualips.Change{Operation: operation, VirtualIP: &virtualips.VirtualIP{
			ID: id, Name: wanted.Name, Address: wanted.Address, RouterID: wanted.VirtualRouterID,
			NodeAddresses: wanted.NodeAddresses, PreferredNodes: wanted.PreferredNodes, TakeBackAfter: wanted.TakeBackAfter,
		}}, func(c virtualips.Change) VirtualIP { return fromVirtualIP(*c.VirtualIP) })
	}

	registerProtected(api, newOperation("list-virtual-ips", http.MethodGet, virtualIPsURL, "Every virtual IP", virtualIPsTag),
		func(context.Context, *struct{}) (*body[VirtualIPList], error) {
			return readFrom(node.VirtualIPs, func(store virtualips.Reader) (VirtualIPList, error) {
				return VirtualIPList{convert(store.VirtualIPs(), fromVirtualIP)}, nil
			})
		})

	registerProtected(api, creation[VirtualIP](api, newOperation("create-virtual-ip", http.MethodPost, virtualIPsURL, "Create a virtual IP", virtualIPsTag, http.StatusConflict)),
		func(ctx context.Context, in *body[VirtualIPSettings]) (*created[VirtualIP], error) {
			id := cluster.NewID()
			virtualIP, err := change(ctx, virtualips.Create, id, in.Body)
			if err != nil {
				return nil, err
			}
			return &created[VirtualIP]{creationStatus(id, virtualIP.Body.ID), virtualIP.Body}, nil
		})

	registerProtected(api, newOperation("get-virtual-ip", http.MethodGet, virtualIPURL, "One virtual IP", virtualIPsTag, http.StatusNotFound),
		func(_ context.Context, in *VirtualIPPath) (*body[VirtualIP], error) {
			return readFrom(node.VirtualIPs, func(store virtualips.Reader) (VirtualIP, error) {
				virtualIP, err := store.VirtualIP(in.VirtualIPID)
				return fromVirtualIP(virtualIP), err
			})
		})

	registerProtected(api, described(newOperation("replace-virtual-ip", http.MethodPut, virtualIPURL, "Replace a virtual IP's settings", virtualIPsTag, http.StatusNotFound, http.StatusConflict),
		"Another address, virtual_router_id or node_addresses starts a new election, during which nobody holds the address for about 2 seconds."),
		func(ctx context.Context, in *struct {
			VirtualIPPath
			Body VirtualIPSettings
		}) (*body[VirtualIP], error) {
			return change(ctx, virtualips.Replace, in.VirtualIPID, in.Body)
		})

	registerProtected(api, newOperation("delete-virtual-ip", http.MethodDelete, virtualIPURL, "Delete a virtual IP", virtualIPsTag, http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *VirtualIPPath) (*struct{}, error) {
			return deleteWith(ctx, node.ChangeVirtualIPs, virtualips.Change{Operation: virtualips.Delete, VirtualIP: &virtualips.VirtualIP{ID: in.VirtualIPID}})
		})

	registerProtected(api, described(newOperation("take-over-virtual-ip", http.MethodPost, takeoverURL, "Become a virtual IP's owner", virtualIPsTag, http.StatusNotFound), takeoverText+" It does not move the address to another node."),
		func(ctx context.Context, in *VirtualIPPath) (*body[VirtualIP], error) {
			return change(ctx, virtualips.TakeOver, in.VirtualIPID, VirtualIPSettings{})
		})

	registerProtected(api, described(newOperation("list-virtual-ip-statuses", http.MethodGet, "/v1/virtual-ip-status", "What the node that answers does about every virtual IP", virtualIPsTag),
		"The nodes elect the holder among themselves without the replicated state, so each node knows only about itself. A node whose replicated state stopped still answers, for the emergency admin."),
		func(context.Context, *struct{}) (*body[VirtualIPStatusList], error) {
			return readFrom(node.LastVirtualIPs, func(store virtualips.Reader) (VirtualIPStatusList, error) {
				return VirtualIPStatusList{node.Status().NodeID, convert(store.VirtualIPs(), func(v virtualips.VirtualIP) VirtualIPStatus {
					status := manager.Status(v.ID)
					return VirtualIPStatus{v.ID, v.Name, string(status.State), status.Problem}
				})}, nil
			})
		})
}

func fromVirtualIP(v virtualips.VirtualIP) VirtualIP {
	return VirtualIP{v.ID, VirtualIPSettings{v.Name, v.Address, v.RouterID, listed(v.NodeAddresses), listed(v.PreferredNodes), v.TakeBackAfter}, fromOwner(v.Owner)}
}
