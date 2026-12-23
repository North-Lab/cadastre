package harness

// The Spec's release targets that more than one test package measures.
const (
	// BlockedDomainsTarget is how many domains the other targets assume.
	BlockedDomainsTarget = 500_000
	MemoryTarget         = 1 << 30
)
