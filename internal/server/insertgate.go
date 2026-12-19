// Ref: .teos/adr/ADR-015-insert-no-enter.md — server-side invocation
// serialization and cardinality. The first-party client queues insert
// invocations for ordering, but the websocket is an authenticated API,
// not a trusted boundary: parallel tabs or non-first-party clients must
// not fan out synchronous SSH probe chains or node classify round trips.
// One invocation per session may classify at a time, and a small global
// cardinality bounds total evidence work. Excess invocations receive the
// registered classification_busy denial rather than queueing unbounded
// work behind slow endpoints.
package server

// insertGateState is lazy because tests legitimately construct Server as
// a struct literal; production uses the same path through New.
type insertGateState struct {
	slots    chan struct{}
	sessions map[string]bool
}

func (s *Server) initInsertGate() {
	max := s.cfg.InsertMaxInFlight
	if max <= 0 {
		max = 4
	}
	s.insertGate = &insertGateState{
		slots:    make(chan struct{}, max),
		sessions: map[string]bool{},
	}
}

// acquireInsert claims one session-scoped and one global classification
// slot atomically enough for admission control: the global slot is taken
// first, then the session mark is checked and set under one mutex. There
// is no ordering inversion because the session mutex is never held while
// waiting on the semaphore (acquisition is non-blocking by design).
func (s *Server) acquireInsert(sessionID string) (release func(), ok bool) {
	s.insertOnce.Do(s.initInsertGate)
	g := s.insertGate
	select {
	case g.slots <- struct{}{}:
	default:
		return nil, false
	}
	s.insertMu.Lock()
	if g.sessions[sessionID] {
		s.insertMu.Unlock()
		<-g.slots
		return nil, false
	}
	g.sessions[sessionID] = true
	s.insertMu.Unlock()
	return func() {
		s.insertMu.Lock()
		delete(g.sessions, sessionID)
		s.insertMu.Unlock()
		<-g.slots
	}, true
}
