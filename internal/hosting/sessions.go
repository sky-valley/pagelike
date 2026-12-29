package hosting

import (
	"math/rand/v2"
	"sync"
	"time"
)

// sessionTrust is the longest the identity authority's acceptance of a
// session is remembered (docs/spec/hosting.md R-HOST-2): a revocation there
// ends participation here within this time.
const sessionTrust = time.Minute

// acceptedSession is one session reference on one site. The authority
// answers for the pair, so an acceptance never carries to another site.
type acceptedSession struct{ site, session string }

// acceptedSessions remembers until when each session the identity authority
// accepted is trusted without asking again (R-HOST-2). Only acceptances are
// kept: a refusal or a failure is asked about again at the next check.
type acceptedSessions struct {
	mu    sync.Mutex
	until map[acceptedSession]time.Time
	sweep int // the size at which lapsed entries are next dropped
}

// stands reports whether an acceptance of k is still remembered at now.
func (a *acceptedSessions) stands(k acceptedSession, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.until[k])
}

// remember keeps an acceptance of k that was asked for at asked. It lapses
// 45 to 60 seconds later: the spread keeps sessions that began together
// from all being asked about again in the same second.
func (a *acceptedSessions) remember(k acceptedSession, asked time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.until == nil {
		a.until = map[acceptedSession]time.Time{}
	}
	if len(a.until) >= a.sweep {
		for old, until := range a.until {
			if !asked.Before(until) {
				delete(a.until, old)
			}
		}
		a.sweep = max(1024, 2*len(a.until))
	}
	a.until[k] = asked.Add(sessionTrust - rand.N(sessionTrust/4))
}

// forget drops what is remembered of k: the authority has refused it.
func (a *acceptedSessions) forget(k acceptedSession) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.until, k)
}
