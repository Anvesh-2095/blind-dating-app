package spatial

import (
	"errors"
	"fmt"
	"github.com/uber/h3-go/v4"
	"math"
)

var (
	ErrBadLatitude  = errors.New("latitude must be between -90 and 90")
	ErrBadLongitude = errors.New("longitude must be between -180 and 180")
	ErrBadCell      = errors.New("not a valid H3 cell")
)

// Indexer wraps H3 at one fixed resolution.
//
// Every H3 call in the codebase goes through this type. The library's API has
// shifted between v4 minor versions, so keeping the surface in one file means
// an upgrade touches one place instead of the whole engine.
type Indexer struct {
	resolution int
}

func NewIndexer(resolution int) (*Indexer, error) {
	if resolution < 0 || resolution > 15 {
		return nil, fmt.Errorf("h3 resolution must be 0-15, got %d", resolution)
	}
	return &Indexer{resolution: resolution}, nil
}

func (ix *Indexer) Resolution() int { return ix.resolution }

// ValidateCoords rejects impossible coordinates. This maps to HTTP 422 (§4):
// a malformed body is a client bug, out-of-range coordinates are a data bug,
// and the logs should distinguish them.
//
// Note (0, 0) is a legitimate point in the Gulf of Guinea and cannot be
// rejected here. A client that forgot to set location will look like a user
// at Null Island. If that matters, require an explicit "has_location" flag
// at the gateway rather than guessing here.
func ValidateCoords(lat, lng float64) error {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || lat < -90 || lat > 90 {
		return ErrBadLatitude
	}
	if math.IsNaN(lng) || math.IsInf(lng, 0) || lng < -180 || lng > 180 {
		return ErrBadLongitude
	}
	return nil
}

// CellFor converts coordinates to the H3 cell string at this indexer's
// resolution. The string form ("871f0d48affffff") is what goes into Redis keys
// and the queue payload.
func (ix *Indexer) CellFor(lat, lng float64) (string, error) {
	if err := ValidateCoords(lat, lng); err != nil {
		return "", err
	}

	cell, err := h3.LatLngToCell(h3.NewLatLng(lat, lng), ix.resolution)
	if err != nil {
		return "", fmt.Errorf("h3 conversion failed: %w", err)
	}
	return cell.String(), nil
}

// ParseCell converts the stored string form back to an H3 cell.
// The engine needs this: payloads carry hex as a string.
func ParseCell(hex string) (h3.Cell, error) {
	cell := h3.Cell(h3.IndexFromString(hex))
	if !cell.IsValid() {
		return 0, fmt.Errorf("%w: %q", ErrBadCell, hex)
	}
	return cell, nil
}

// Rings returns cells grouped by exact grid distance from the origin:
// result[0] is the origin alone, result[1] the six adjacent cells, and so on
// through maxK. The grouping is what §7.3's distance penalty needs — a
// candidate's ring index determines its penalty, so gather must preserve it
// rather than flattening everything into one list.
//
// Built by differencing successive GridDisks rather than calling a ring
// function directly: GridDisk is the most stable part of the v4 API across
// versions, and set-differencing it is trivially correct.
func (ix *Indexer) Rings(originHex string, maxK int) ([][]string, error) {
	if maxK < 0 {
		return nil, fmt.Errorf("maxK must be >= 0, got %d", maxK)
	}

	origin, err := ParseCell(originHex)
	if err != nil {
		return nil, err
	}

	rings := make([][]string, maxK+1)
	seen := make(map[h3.Cell]bool)

	for k := 0; k <= maxK; k++ {
		disk, err := h3.GridDisk(origin, k)
		if err != nil {
			return nil, fmt.Errorf("gridDisk k=%d: %w", k, err)
		}

		ring := make([]string, 0, len(disk))
		for _, c := range disk {
			// Pentagon cells make GridDisk return fewer neighbours and, in
			// some builds, zero-valued placeholders. Skip anything invalid
			// rather than crashing (§8).
			if c == 0 || !c.IsValid() {
				continue
			}
			if seen[c] {
				continue // belongs to a nearer ring
			}
			seen[c] = true
			ring = append(ring, c.String())
		}
		rings[k] = ring
	}

	return rings, nil
}

// Distance returns the grid distance between two cells, used to enforce the
// symmetry rule (§8): a pair may only form if both users' current k covers
// the distance between them.
//
// Prefer the ring index from Rings() when you already have it — this exists
// for the symmetry check, where the two users were gathered from different
// centers and neither ring index applies to the other.
func Distance(aHex, bHex string) (int, error) {
	a, err := ParseCell(aHex)
	if err != nil {
		return 0, err
	}
	b, err := ParseCell(bHex)
	if err != nil {
		return 0, err
	}

	d, err := h3.GridDistance(a, b)
	if err != nil {
		return 0, fmt.Errorf("grid distance: %w", err)
	}
	return d, nil
}
