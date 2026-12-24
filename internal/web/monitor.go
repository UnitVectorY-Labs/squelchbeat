package web

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type license struct {
	State, County, City, Call, Site string
	Channels                        []int64
	Matches                         int
}

func readLicenses(path string) ([]license, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	var result []license
	for _, row := range rows {
		if len(row) < 6 {
			return nil, fmt.Errorf("short FCC row")
		}
		l := license{State: row[0], County: row[1], City: row[2], Call: row[3], Site: row[4]}
		for _, channel := range row[5:] {
			hz, err := strconv.ParseInt(channel, 10, 64)
			if err != nil {
				return nil, err
			}
			l.Channels = append(l.Channels, hz)
		}
		result = append(result, l)
	}
	return result, nil
}

func (s *Server) handleSystems(w http.ResponseWriter, r *http.Request) {
	slug := r.URL.Query().Get("system")
	systems, _ := s.listSystems(r.Context())
	sites, err := s.listConfiguredSiteFreqs(r.Context(), slug)
	if err != nil {
		http.Error(w, "Sites unavailable", 500)
		return
	}
	known := map[int64]bool{}
	for _, site := range sites {
		for _, f := range site.Freqs {
			known[f.FreqHz] = true
		}
	}
	state := strings.ToUpper(r.URL.Query().Get("region"))
	states := map[string]bool{}
	var results []license
	for _, l := range s.licenses {
		states[l.State] = true
		if l.State != state {
			continue
		}
		for _, hz := range l.Channels {
			if known[hz] {
				l.Matches++
			}
		}
		results = append(results, l)
	}
	s.render(w, r, "systems.html", pageBase{Title: "Systems & sites — Squelchbeat", NavSection: "monitor", SubTab: "systems", SystemSlug: slug, Systems: systems, Data: map[string]any{"SiteFreqs": sites, "States": states, "Region": state, "Licenses": results}})
}

type loadBin struct {
	Start       time.Time
	Calls, Peak int
}
type edge struct {
	at    time.Time
	delta int
}

// Count simultaneous stored call intervals, treating touching endpoints as disjoint.
func utilization(end time.Time, edges []edge) []loadBin {
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].at.Equal(edges[j].at) {
			return edges[i].delta < edges[j].delta
		}
		return edges[i].at.Before(edges[j].at)
	})
	bins := make([]loadBin, 12)
	active := 0
	for i := range bins {
		b := &bins[i]
		b.Start = end.Add(-time.Hour + time.Duration(i)*5*time.Minute)
		for len(edges) > 0 && edges[0].at.Before(b.Start) {
			active += edges[0].delta
			edges = edges[1:]
		}
		b.Peak = active
		for len(edges) > 0 && edges[0].at.Before(b.Start.Add(5*time.Minute)) {
			e := edges[0]
			edges = edges[1:]
			if e.at.Equal(b.Start) && e.delta < 0 {
				b.Peak--
			}
			active += e.delta
			if e.delta > 0 {
				b.Calls++
				b.Peak = max(b.Peak, active)
			}
		}
	}
	return bins
}

func (s *Server) receiverLoad(ctx context.Context, c *CollectorView, slug string) error {
	now := time.Now().UTC()
	rows, err := s.pool.Query(ctx, `SELECT started_at,ended_at FROM calls c JOIN systems s ON s.id=c.system_id
 WHERE collector_id=$1 AND ended_at>$2 AND started_at<$3 AND ended_at>started_at AND ($4='' OR s.slug=$4)`, c.ID, now.Add(-time.Hour), now, slug)
	if err != nil {
		return err
	}
	defer rows.Close()
	var edges []edge
	for rows.Next() {
		var a, b time.Time
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		edges = append(edges, edge{a, 1}, edge{b, -1})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.Load = utilization(now, edges)
	c.Capacity, _ = strconv.Atoi(os.Getenv("SQUELCHBEAT_RECORDER_SLOTS"))
	c.Scale = max(1, c.Capacity)
	for _, b := range c.Load {
		c.Scale = max(c.Scale, b.Peak)
		c.Peak = max(c.Peak, b.Peak)
		c.HourCalls += b.Calls
	}
	return nil
}
