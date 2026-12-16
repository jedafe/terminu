// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth)
// Memory-only byte-position ring: base_seq is the first byte still
// retained, next_seq one past the last byte ever written. Overflow evicts
// the oldest bytes so the ring stays one contiguous newest suffix — no
// random/middle eviction that would make loss intervals ambiguous.
package ptyhost

import "sync"

type ringChunk struct {
	start uint64 // absolute byte offset of data[0]
	data  []byte
}

type byteRing struct {
	mu     sync.Mutex
	chunks []ringChunk
	cap    int
	size   int
	next   uint64 // bytes ever written (sequence starts at 0)
}

func newByteRing(capBytes int) *byteRing {
	if capBytes < 4096 {
		capBytes = 4096
	}
	return &byteRing{cap: capBytes}
}

// append copies data into the ring and returns the new next_seq.
func (r *byteRing) append(data []byte) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	r.chunks = append(r.chunks, ringChunk{start: r.next, data: cp})
	r.size += len(cp)
	r.next += uint64(len(cp))
	for r.size > r.cap && len(r.chunks) > 0 {
		over := r.size - r.cap
		first := r.chunks[0]
		if len(first.data) <= over {
			r.size -= len(first.data)
			r.chunks = r.chunks[1:]
		} else {
			// partial eviction — the chunk straddles the cap boundary;
			// trim its front so base stays byte-exact
			r.chunks[0].data = first.data[over:]
			r.chunks[0].start = first.start + uint64(over)
			r.size -= over
		}
	}
	return r.next
}

// positions returns base_seq and next_seq.
func (r *byteRing) positions() (base, next uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.chunks) == 0 {
		return r.next, r.next
	}
	return r.chunks[0].start, r.next
}

// read copies out up to max bytes starting at absolute position pos.
// avail is false when pos fell behind base_seq (bytes lost) — the caller
// must surface explicit loss rather than guessing.
func (r *byteRing) read(pos uint64, max int) (out []byte, avail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.chunks) == 0 {
		return nil, pos == r.next
	}
	base := r.chunks[0].start
	if pos < base {
		return nil, false
	}
	for _, c := range r.chunks {
		end := c.start + uint64(len(c.data))
		if pos >= end {
			continue
		}
		off := pos - c.start
		// the cap is the REMAINING budget, never the full max: chunk
		// boundaries are append-shaped, so most reads span several, and
		// capping each chunk at max returns up to nearly 2× what the
		// caller budgeted — for the relay that budget is the distance to
		// the credit frontier, so the overrun is output central never
		// granted. Backpressure cannot hold when the floor lies.
		remaining := uint64(max) - uint64(len(out))
		take := uint64(len(c.data)) - off
		if take > remaining {
			take = remaining
		}
		out = append(out, c.data[off:off+take]...)
		pos += take
		if len(out) >= max {
			break
		}
	}
	return out, true
}
