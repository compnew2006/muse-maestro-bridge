package client

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// QuietWindow is a daily quiet-hours window in one timezone. New
// work arriving inside it is answered with a clear note (noted to the maestro, to the
// maestro) instead of silently queueing until morning, and queued
// work is not woken inside it. Owner override always wakes.
type QuietWindow struct {
	StartMin int // minutes after midnight, local
	EndMin   int
	Loc      *time.Location
}

// ParseQuietWindow parses "HH:MM" start/end. Both empty disables
// quiet hours. A window may wrap midnight (23:00-07:00). Equal
// start and end is ambiguous (never vs always) and is not accepted.
func ParseQuietWindow(start, end string, loc *time.Location) (QuietWindow, bool, error) {
	if start == "" && end == "" {
		return QuietWindow{}, false, nil
	}
	if start == "" || end == "" {
		return QuietWindow{}, false, fmt.Errorf("client: quiet hours need both start and end")
	}
	if loc == nil {
		loc = time.UTC
	}
	startMin, err := parseHHMM(start)
	if err != nil {
		return QuietWindow{}, false, fmt.Errorf("client: quiet start: %w", err)
	}
	endMin, err := parseHHMM(end)
	if err != nil {
		return QuietWindow{}, false, fmt.Errorf("client: quiet end: %w", err)
	}
	if startMin == endMin {
		return QuietWindow{}, false, fmt.Errorf("client: quiet start and end are equal (%s); use empty for no quiet hours", start)
	}
	return QuietWindow{StartMin: startMin, EndMin: endMin, Loc: loc}, true, nil
}

func parseHHMM(s string) (int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 0, fmt.Errorf("%q hour out of range", s)
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return 0, fmt.Errorf("%q minute out of range", s)
	}
	return hour*60 + minute, nil
}

// Contains reports whether t falls inside the window (start
// inclusive, end exclusive), in the window's timezone.
func (q QuietWindow) Contains(t time.Time) bool {
	local := t.In(q.Loc)
	minutes := local.Hour()*60 + local.Minute()
	if q.StartMin < q.EndMin {
		return minutes >= q.StartMin && minutes < q.EndMin
	}
	return minutes >= q.StartMin || minutes < q.EndMin
}
