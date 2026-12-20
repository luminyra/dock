package dock

import (
	"context"
	"crypto/rand"
	"sync"
	"time"
)

// Session is the state dock keeps for a legacy HTTP client between its
// initialize request and DELETE, when Options.Sessions is set.
type Session struct {
	// ID is the Mcp-Session-Id: 52 base32 characters holding 256 random
	// bits.
	ID string `json:"id"`
	// Version is the negotiated protocol revision.
	Version string `json:"version"`
	// Subject and Tenant bind the session to the principal that opened it;
	// another principal presenting the ID gets 404.
	Subject string `json:"subject"`
	Tenant  string `json:"tenant,omitzero"`
	// Created is when initialize ran.
	Created time.Time `json:"created"`
}

// SessionStore keeps sessions. Implement it over a shared store, such as a
// database or cache, when several replicas serve the same clients; use
// [NewMemorySessions] for one process. Get reports a missing or expired
// session with ok false and a nil error.
type SessionStore interface {
	Create(ctx context.Context, s Session) error
	Get(ctx context.Context, id string) (s Session, ok bool, err error)
	Delete(ctx context.Context, id string) error
}

// NewMemorySessions returns an in-process [SessionStore] that forgets a
// session ttl after it was created (zero means 24 hours) and keeps at most
// limit sessions (zero means 10,000), dropping the oldest to make room. A
// subject and tenant keep at most 100 sessions (or limit, if smaller): a
// new one beyond that replaces their own oldest, so that one principal
// cannot push out everyone else's sessions.
func NewMemorySessions(ttl time.Duration, limit int) SessionStore {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if limit <= 0 {
		limit = 10_000
	}
	return &memorySessions{ttl: ttl, limit: limit, m: map[string]Session{}, now: time.Now}
}

// maxSessionsPerSubject is the most sessions a memory store keeps for one
// subject and tenant.
const maxSessionsPerSubject = 100

type memorySessions struct {
	mu    sync.Mutex
	ttl   time.Duration
	limit int
	m     map[string]Session
	order []string // creation order, may hold deleted IDs
	now   func() time.Time
}

func (m *memorySessions) Create(_ context.Context, s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	own, oldest := 0, ""
	for _, id := range m.order {
		if o, ok := m.m[id]; ok && o.Subject == s.Subject && o.Tenant == s.Tenant {
			if own == 0 {
				oldest = id
			}
			own++
		}
	}
	if own >= min(maxSessionsPerSubject, m.limit) {
		delete(m.m, oldest)
	}
	for len(m.m) >= m.limit && len(m.order) > 0 {
		delete(m.m, m.order[0])
		m.order = m.order[1:]
	}
	if len(m.order) > 2*m.limit {
		live := m.order[:0]
		for _, id := range m.order {
			if _, ok := m.m[id]; ok {
				live = append(live, id)
			}
		}
		m.order = live
	}
	m.m[s.ID] = s
	m.order = append(m.order, s.ID)
	return nil
}

func (m *memorySessions) Get(_ context.Context, id string) (Session, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.m[id]
	if ok && m.now().Sub(s.Created) > m.ttl {
		delete(m.m, id)
		return Session{}, false, nil
	}
	return s, ok, nil
}

func (m *memorySessions) Delete(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.m, id)
	return nil
}

func newSessionID() string { return rand.Text() + rand.Text() }
