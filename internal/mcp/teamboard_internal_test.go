package bridgemcp

import (
	"errors"
	"strings"
	"testing"
)

// A maestro board build failure is named in the team_status note
// with the consequence (rows missing, not empty), never silently
// dropped.
func TestBoardErrorNoteSurfacesFailure(t *testing.T) {
	note := boardErrorNote(errors.New("store unavailable"))
	if !strings.Contains(note, "Team board rows unavailable") ||
		!strings.Contains(note, "store unavailable") ||
		!strings.Contains(note, "missing from this status, not empty") {
		t.Fatalf("board error note = %q", note)
	}
}
