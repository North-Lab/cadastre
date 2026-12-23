package forward

import (
	"context"
	"errors"
	"time"

	"github.com/North-Lab/cadastre/internal/wire"
)

// Outcome is what came of a question to an upstream.
type Outcome string

const (
	GotAnswer Outcome = "answered"
	// GotErrorCode is for an answer such as SERVFAIL, after which the next upstream is asked.
	GotErrorCode Outcome = "error-code"
	// GotUnusable is for something other than an answer to the question.
	GotUnusable Outcome = "unusable"
	TimedOut    Outcome = "timeout"
	// Failed is for everything else, such as a connection that was refused.
	Failed Outcome = "failed"
)

// Asked is one question to one upstream. Checks are not questions.
type Asked struct {
	// Upstream is the name of the upstream that the question was meant for.
	// Another one can have the same server.
	Upstream string
	Server   wire.Server
	Outcome  Outcome
	Took     time.Duration
}

func outcomeOf(response wire.Response, err error) Outcome {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return TimedOut
	case errors.Is(err, wire.ErrUnusable), errors.Is(err, errReferral):
		return GotUnusable
	case err != nil:
		return Failed
	case isErrorCode(response.Code):
		return GotErrorCode
	default:
		return GotAnswer
	}
}

func isErrorCode(code wire.Code) bool { return code != wire.Success && code != wire.NameError }

// CacheUse returns how many answers the cache has, about how many bytes they
// take, and how many they may take.
func (a *Answerer) CacheUse() (entries, size, limit int) {
	entries, size = a.cache.use()
	return entries, size, a.cache.limit
}

// InUse returns whether each configured upstream is in use, by its name. One
// that was never asked is.
func (a *Answerer) InUse() map[string]bool {
	a.upstreams.mu.Lock()
	defer a.upstreams.mu.Unlock()
	inUse := map[string]bool{}
	for _, server := range a.settings.Servers() {
		u, known := a.upstreams.known[server.Server]
		inUse[server.Name] = !known || !u.out.Load()
	}
	return inUse
}
