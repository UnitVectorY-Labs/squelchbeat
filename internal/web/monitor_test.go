package web

import (
	"testing"
	"time"
)

func TestUtilizationBoundaries(t *testing.T) {
	start := time.Unix(0, 0)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	bins := utilization(at(60), []edge{{at(-1), 1}, {at(2), 1}, {at(5), 1}, {at(5), -1}, {at(5), -1}, {at(10), -1}})
	if bins[0].Peak != 2 || bins[0].Calls != 1 || bins[1].Peak != 1 || bins[1].Calls != 1 || bins[2].Peak != 0 {
		t.Fatal(bins)
	}
}
