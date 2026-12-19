package server

import (
	"testing"

	"github.com/jedafe/terminu/internal/config"
)

func TestInsertAdmissionSerializesSessionsAndBoundsGlobalInflight(t *testing.T) {
	s := &Server{cfg: &config.Config{InsertMaxInFlight: 1}}
	release, ok := s.acquireInsert("s1")
	if !ok {
		t.Fatal("first insert admission denied")
	}
	if _, ok := s.acquireInsert("s1"); ok {
		t.Fatal("same-session concurrent insert admitted — serialization broken")
	}
	if _, ok := s.acquireInsert("s2"); ok {
		t.Fatal("second global insert admitted at cardinality one")
	}
	release()
	if _, ok := s.acquireInsert("s2"); !ok {
		t.Fatal("released insert slot was not reusable")
	}
}

func TestInsertAdmissionParallelSessionsUntilConfiguredCap(t *testing.T) {
	s := &Server{cfg: &config.Config{InsertMaxInFlight: 2}}
	r1, ok1 := s.acquireInsert("s1")
	r2, ok2 := s.acquireInsert("s2")
	if !ok1 || !ok2 {
		t.Fatal("parallel sessions below the configured cap denied")
	}
	if _, ok := s.acquireInsert("s3"); ok {
		t.Fatal("third global insert admitted beyond the configured cap")
	}
	r1()
	r2()
}
