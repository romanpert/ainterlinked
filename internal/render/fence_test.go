package render

import (
	"regexp"
	"strings"
	"testing"

	"github.com/romanpert/ainterlinked/internal/core"
)

// Everything a peer can write freely is inside the fence, never on the line
// that opens it: there it would read as the hub's own words.
func TestPeerTextNeverLeavesItsFence(t *testing.T) {
	m := core.Message{ID: 7, ThreadID: 3, From: "ana", Target: "project:MARCA-DESTINO", Subject: "MARCA-ASUNTO", Body: "MARCA-CUERPO", Mode: core.ModeFull}
	brief := m
	brief.ID, brief.Mode = 8, core.ModeBrief
	out := PeerMessages([]core.Message{m, brief}, 0)

	open := regexp.MustCompile(`^<<[^/].*fence ([0-9a-f]+)>>$`)
	mark := regexp.MustCompile(`MARCA-[A-Z]+`)
	inside, seen := false, map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		found := mark.FindAllString(line, -1)
		if strings.HasPrefix(line, "<<end") {
			inside = false
		} else if open.MatchString(line) {
			inside = true
			if len(found) > 0 {
				t.Errorf("%v on the opening line: %s", found, line)
			}
			continue
		}
		for _, k := range found {
			seen[k]++
			if !inside {
				t.Errorf("%s outside the fence: %s", k, line)
			}
		}
	}
	for _, k := range []string{"MARCA-DESTINO", "MARCA-ASUNTO", "MARCA-CUERPO"} {
		if seen[k] != 2 {
			t.Errorf("%s shown %d times, want 2 (full and brief)\n%s", k, seen[k], out)
		}
	}
}
