package spatial

import "testing"

// TestRingSizes is the single most important test in this package.
//
// GridDisk returns a FILLED disk (1, 7, 19 cells at k=0,1,2). Rings() must
// difference successive disks to yield exact rings (1, 6, 12). If that
// differencing ever breaks, the distance penalty silently applies the wrong
// value to every candidate — no error, just quietly worse matches.
func TestRingSizes(t *testing.T) {
	ix, err := NewIndexer(7)
	if err != nil {
		t.Fatal(err)
	}

	hex, err := ix.CellFor(26.1445, 91.7362) // Guwahati
	if err != nil {
		t.Fatal(err)
	}

	rings, err := ix.Rings(hex, 2)
	if err != nil {
		t.Fatal(err)
	}

	want := []int{1, 6, 12}
	for k, n := range want {
		if got := len(rings[k]); got != n {
			t.Errorf("ring k=%d: got %d cells, want %d", k, got, n)
		}
	}
}

func TestRingsAreDisjoint(t *testing.T) {
	ix, _ := NewIndexer(7)
	hex, _ := ix.CellFor(26.1445, 91.7362)

	rings, err := ix.Rings(hex, 2)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]int{}
	for k, ring := range rings {
		for _, c := range ring {
			if prev, dup := seen[c]; dup {
				t.Errorf("cell %s appears in ring %d and ring %d", c, prev, k)
			}
			seen[c] = k
		}
	}
}

func TestRejectsBadCoords(t *testing.T) {
	ix, _ := NewIndexer(7)

	cases := []struct {
		name     string
		lat, lng float64
	}{
		{"latitude too high", 91.0, 0},
		{"latitude too low", -91.0, 0},
		{"longitude too high", 0, 181.0},
		{"longitude too low", 0, -181.0},
	}

	for _, c := range cases {
		if _, err := ix.CellFor(c.lat, c.lng); err == nil {
			t.Errorf("%s: expected error, got none", c.name)
		}
	}
}

func TestParseCellRejectsGarbage(t *testing.T) {
	// IndexFromString does not validate; ParseCell must.
	if _, err := ParseCell("not-a-hex"); err == nil {
		t.Error("expected error for garbage cell string")
	}
	if _, err := ParseCell(""); err == nil {
		t.Error("expected error for empty cell string")
	}
}

func TestRoundTrip(t *testing.T) {
	ix, _ := NewIndexer(7)
	hex, err := ix.CellFor(26.1445, 91.7362)
	if err != nil {
		t.Fatal(err)
	}

	cell, err := ParseCell(hex)
	if err != nil {
		t.Fatal(err)
	}
	if cell.String() != hex {
		t.Errorf("round trip: got %s, want %s", cell.String(), hex)
	}
}

func TestDistanceIsZeroForSameCell(t *testing.T) {
	ix, _ := NewIndexer(7)
	hex, _ := ix.CellFor(26.1445, 91.7362)

	d, err := Distance(hex, hex)
	if err != nil {
		t.Fatal(err)
	}
	if d != 0 {
		t.Errorf("distance to self: got %d, want 0", d)
	}
}

func TestNewIndexerRejectsBadResolution(t *testing.T) {
	if _, err := NewIndexer(-1); err == nil {
		t.Error("expected error for resolution -1")
	}
	if _, err := NewIndexer(16); err == nil {
		t.Error("expected error for resolution 16")
	}
}
