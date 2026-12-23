package vrrp

import (
	"net/netip"
	"slices"
	"time"

	"github.com/North-Lab/cadastre/internal/virtualips"
)

const (
	// advertisementInterval makes a node take over 1.5 to 1.8 seconds after the last
	// sign of the holder (RFC 9568, section 6.1). The usual second would make it 3 to 4.
	advertisementInterval = 500 * time.Millisecond
	missedAdvertisements  = 3
)

// Priorities of RFC 9568, section 6.1.
const (
	givesUp        = 0
	otherPriority  = 150
	leastPreferred = mostPreferred - (virtualips.MaxPreferredNodes-1)*preferenceStep
	preferenceStep = 5
	mostPreferred  = 200

	// A holder at or below this has a replicated state that stopped (ADR 0002).
	highestStopped = 1 + (mostPreferred-otherPriority)/preferenceStep

	// These are for a holder that is not in lasting touch with a leader.
	lostLeadership   = 40
	withoutLeader    = 50
	foundLeader      = 51
	foundLongAgo     = 149
	lastingContact   = 5 * time.Second
	inLastingContact = 255
)

// priorityOf is for the node with this ID.
func priorityOf(node string, preferred []string) uint8 {
	if place := slices.Index(preferred, node); place >= 0 {
		return uint8(max(leastPreferred, mostPreferred-place*preferenceStep))
	}
	return otherPriority
}

// stoppedPriority keeps the order among the nodes whose state stopped, below all others.
func stoppedPriority(priority uint8) uint8 {
	return 1 + (priority-otherPriority)/preferenceStep
}

type action int

const (
	nothing action = iota
	// takeAddress is to be followed by a call of took.
	takeAddress
	// advertise is only for the holder.
	advertise
	// dropAddress is without a word to the others, because another node has it.
	dropAddress
)

// elector is the state machine of RFC 9568, section 6.4, for one virtual IP. It
// starts as a Backup. The caller ends it for the state Initialize.
type elector struct {
	self          netip.Addr
	priority      uint8
	takeBackAfter time.Duration
	// limit is the highest priority that this node may advertise now.
	limit func() uint8
	// stateStopped is whether this node's replicated state has stopped, so that its DNS
	// answers from an old one.
	stateStopped func() bool

	holding bool
	// due is when to take the address, or when to advertise next.
	due time.Time
	// interval is that of the holder.
	interval time.Duration
	// awakeAt is when the elector last had a turn.
	awakeAt time.Time
	// steadySince is when this node last came back from anything that cost it the address.
	steadySince time.Time
}

func newElector(self netip.Addr, priority uint8, takeBackAfter time.Duration, limit func() uint8, stateStopped func() bool, steadySince, now time.Time) *elector {
	e := &elector{
		self: self, priority: priority, takeBackAfter: takeBackAfter, limit: limit, stateStopped: stateStopped,
		steadySince: steadySince, awakeAt: now, interval: advertisementInterval,
	}
	e.waitForHolder(now)
	return e
}

func (e *elector) skew() time.Duration {
	priority := e.priority
	if e.stateStopped() {
		priority = stoppedPriority(priority)
	}
	return time.Duration(256-int(priority)) * e.interval / 256
}

func (e *elector) waitForHolder(now time.Time) {
	e.due = now.Add(missedAdvertisements*e.interval + e.skew())
}

// advertised is the priority that a holder tells the others. After the network was
// split, two nodes hold the address, and the one that was cut off must give way,
// or an unstable network would move the address twice each time. Which one that was
// shows in the contact with the leader of the cluster. No node needs a leader to
// take the address or to keep it. A node whose state stopped comes after all of these.
func (e *elector) advertised() uint8 {
	if e.stateStopped() {
		return stoppedPriority(e.priority)
	}
	return min(e.priority, e.limit())
}

// takesFrom is whether to take the address from a holder that works.
func (e *elector) takesFrom(priority uint8, now time.Time) bool {
	switch {
	case priority >= e.advertised():
		return false
	case priority <= highestStopped:
		return !e.stateStopped()
	default:
		// A holder without a leader is no reason to move the address.
		return priority > foundLongAgo && e.steady(now)
	}
}

// wake is to be called at least once per advertisementInterval. It notices that this
// process did not run for a while. Another node can then have the address, and the
// packets that say so can still be unread.
func (e *elector) wake(now time.Time) action {
	pause := now.Sub(e.awakeAt)
	e.awakeAt = now
	if e.stateStopped() {
		e.steadySince = now
	}
	if e.holding && now.Sub(e.due) >= (missedAdvertisements-1)*e.interval || !e.holding && pause > 2*advertisementInterval {
		return e.giveWay(now)
	}
	return nothing
}

func (e *elector) tick(now time.Time) action {
	if a := e.wake(now); a != nothing {
		return a
	}
	switch {
	case now.Before(e.due):
		return nothing
	case e.holding:
		e.due = now.Add(e.interval)
		return advertise
	default:
		return takeAddress
	}
}

// took is called once this node has the address.
func (e *elector) took(now time.Time) {
	e.holding = true
	e.interval = advertisementInterval
	e.due = now.Add(e.interval)
}

func (e *elector) steady(now time.Time) bool { return now.Sub(e.steadySince) >= e.takeBackAfter }

func (e *elector) giveWay(now time.Time) action {
	held := e.holding
	e.holding = false
	e.steadySince = now
	e.waitForHolder(now)
	if held {
		return dropAddress
	}
	return nothing
}

// hear takes an advertisement of another node.
func (e *elector) hear(now time.Time, from netip.Addr, priority uint8, interval time.Duration) action {
	if a := e.wake(now); a != nothing {
		return a
	}
	if e.holding {
		own := e.advertised()
		if priority > own || priority == own && from.Compare(e.self) > 0 {
			e.interval = interval
			return e.giveWay(now)
		}
		e.due = now.Add(e.interval)
		return advertise
	}
	switch {
	case priority == givesUp:
		e.due = now.Add(e.skew())
	case !e.takesFrom(priority, now):
		e.interval = interval
		e.waitForHolder(now)
	}
	return nothing
}

// leaderContact is what this node knows of the leader of its cluster.
type leaderContact struct {
	self   string
	leader string
	// lost is whether the last leader before a time without one was this node. A
	// leader that is cut off steps down before the others can elect a new one.
	lost      bool
	missingAt time.Time
}

// observe takes the leader's ID, which is empty while there is none.
func (c *leaderContact) observe(now time.Time, leader string) {
	switch {
	case leader == "":
		c.lost = c.lost || c.leader == c.self
		c.missingAt = now
	case now.Sub(c.missingAt) >= lastingContact:
		c.lost = false
	}
	c.leader = leader
}

// limit is lower the more likely this node was cut off. Such a node can find the
// leader again before it hears the other holder, so contact has to last.
func (c *leaderContact) limit(now time.Time) uint8 {
	contact := now.Sub(c.missingAt)
	switch {
	case c.leader != "" && contact >= lastingContact:
		return inLastingContact
	case c.lost:
		return lostLeadership
	case c.leader == "":
		return withoutLeader
	default:
		return uint8(foundLeader + int(contact*(foundLongAgo-foundLeader)/lastingContact))
	}
}
