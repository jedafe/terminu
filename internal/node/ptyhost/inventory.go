// Ref: .teos/sections/15-remote-node-daemon.md — host_inventory is the one
// logical local reconciliation source per connection, ordered part/last
// fragmented under the catalogued cap; empty inventory is explicit
// absence, not timing ambiguity.
package ptyhost

import (
	"encoding/json"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// buildInventory assembles the logical inventory from live state plus
// durable evidence.
func (h *Host) buildInventory() *hcontrol.HostInventory {
	h.mu.Lock()
	defer h.mu.Unlock()
	inv := &hcontrol.HostInventory{
		Envelope:           hcontrol.Envelope{V: 1, Type: hcontrol.THostInventory},
		Generation:         h.generation,
		Instance:           h.instance,
		BootID:             h.bootID,
		Build:              h.build,
		ProtoMin:           hcontrol.ProtoMin,
		ProtoMax:           hcontrol.ProtoMax,
		Retiring:           h.retiring,
		TombstoneOverflow:  h.tombstoneOverflow,
		InputFinalOverflow: h.inputFinalOverflow,
		MetadataLoss:       h.metadataLoss,
	}
	// per-session eviction markers ride the inventory — central learns
	// exactly which sessions carry coarse input uncertainty
	evicted := map[string]uint64{}
	if ev, err := h.meta.readInputFinal(); err == nil && ev != nil {
		for id, through := range ev.Evicted {
			evicted[id] = through
		}
	} else if err != nil {
		inv.MetadataLoss = true
	}
	for _, s := range h.sessions {
		s.mu.Lock()
		is := hcontrol.InventorySession{
			SessionID: s.id,
			Cols:      s.cols,
			Rows:      s.rows,
		}
		is.BaseSeq, is.NextSeq = s.ring.positions()
		if s.inputOpen {
			epoch, seen, applied := s.inputEpoch, s.inputSeen, s.inputApplied
			is.InputEpoch = &epoch
			is.InputSeen = &seen
			is.InputApplied = &applied
		}
		is.InputFinal = append(is.InputFinal, stripFinal(s.inputFinal)...)
		s.mu.Unlock()
		if through, ok := evicted[s.id]; ok {
			t := through
			is.InputFinalEvictedThrough = &t
		}
		inv.Sessions = append(inv.Sessions, is)
	}
	tombs, tcorrupt, err := h.meta.readTombstones()
	if err != nil || tcorrupt {
		inv.MetadataLoss = true
	}
	if err == nil {
		inv.Tombstones = tombs
	}
	accepts, acorrupt, err := h.meta.readSpawnAcceptances()
	if err != nil || len(acorrupt) > 0 {
		inv.MetadataLoss = true
	}
	if err == nil {
		for _, a := range accepts {
			if a.State == "failed" {
				inv.FailedSpawns = append(inv.FailedSpawns, hcontrol.FailedSpawn{
					SessionID: a.SessionID, Digest: a.Digest, ErrorClass: a.ErrorClass,
				})
			}
		}
	}
	return inv
}

// sendInventory emits the logical inventory, fragmenting into ordered
// part/last frames when one frame cannot carry it. Sessions are the
// dominant bulk; fragmentation splits entries across frames rather than
// ever truncating evidence.
func (h *Host) sendInventory(conn *hcontrol.Conn) error {
	inv := h.buildInventory()
	inv.Part = 0
	inv.Last = true
	buf, err := hcontrol.EncodeControl(inv)
	if err == nil && len(buf) <= h.cfg.InventoryBytes() && len(buf)+1 <= h.cfg.MaxFrameBytes() {
		return conn.WriteFrame(hcontrol.ClassControl, buf)
	}
	// fragmentation: shard session entries across ordered parts; the
	// generation/boot facts repeat on every frame so each part is
	// independently interpretable in order
	part := 0
	remaining := append([]hcontrol.InventorySession(nil), inv.Sessions...)
	for {
		chunk := &hcontrol.HostInventory{
			Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.THostInventory},
			Part:       part,
			Generation: inv.Generation, Instance: inv.Instance,
			BootID: inv.BootID, Build: inv.Build,
			ProtoMin: inv.ProtoMin, ProtoMax: inv.ProtoMax,
			Retiring:           inv.Retiring,
			TombstoneOverflow:  inv.TombstoneOverflow,
			InputFinalOverflow: inv.InputFinalOverflow,
			MetadataLoss:       inv.MetadataLoss,
		}
		if len(remaining) == 0 {
			chunk.Tombstones = inv.Tombstones
			chunk.FailedSpawns = inv.FailedSpawns
		}
		for len(remaining) > 0 {
			chunk.Sessions = append(chunk.Sessions, remaining[0])
			remaining = remaining[1:]
			probe, err := json.Marshal(chunk)
			if err != nil || len(probe) > h.cfg.InventoryBytes()/2 {
				// over budget — put the entry back if it is not alone
				if len(chunk.Sessions) > 1 {
					remaining = append([]hcontrol.InventorySession{chunk.Sessions[len(chunk.Sessions)-1]}, remaining...)
					chunk.Sessions = chunk.Sessions[:len(chunk.Sessions)-1]
				}
				break
			}
		}
		chunk.Last = len(remaining) == 0
		buf, err := hcontrol.EncodeControl(chunk)
		if err != nil {
			return err
		}
		if err := conn.WriteFrame(hcontrol.ClassControl, buf); err != nil {
			return err
		}
		part++
		if chunk.Last {
			return nil
		}
	}
}
