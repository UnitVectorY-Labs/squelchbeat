package web

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// TalkgroupCatalog holds optional operator-defined talkgroup names, descriptions,
// and below-system groupings loaded from SQUELCHBEAT_TALKGROUPS_FILE.
type TalkgroupCatalog struct {
	systems map[string]*systemCatalog
}

type systemCatalog struct {
	byNum      map[int]TalkgroupMeta
	byKey      map[string]TalkgroupMeta
	groupOrder map[string]int
	nextGroup  int
	nextItem   int
}

// TalkgroupMeta describes an operator-defined override for a discovered talkgroup.
type TalkgroupMeta struct {
	Name        string
	Description string
	Group       string
	Category    string
	Order       int
}

type talkgroupCatalogFile struct {
	Systems []talkgroupCatalogSystem `json:"systems"`
}

type talkgroupCatalogSystem struct {
	Slug   string                  `json:"slug"`
	Slugs  []string                `json:"slugs"`
	Groups []talkgroupCatalogGroup `json:"groups"`
}

type talkgroupCatalogGroup struct {
	Name       string                  `json:"name"`
	Talkgroups []talkgroupCatalogEntry `json:"talkgroups"`
}

type talkgroupCatalogEntry struct {
	Num         int    `json:"num"`
	ChannelKey  string `json:"channel_key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Group       string `json:"group"`
	Category    string `json:"category"`
}

// LoadTalkgroupCatalog parses an optional JSON talkgroup catalog file.
// An empty path returns (nil, nil).
func LoadTalkgroupCatalog(path string) (*TalkgroupCatalog, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read talkgroups config %s: %w", path, err)
	}
	var doc talkgroupCatalogFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse talkgroups config %s: %w", path, err)
	}

	cat := &TalkgroupCatalog{
		systems: make(map[string]*systemCatalog),
	}

	for si, sys := range doc.Systems {
		var slugs []string
		if s := strings.TrimSpace(sys.Slug); s != "" {
			slugs = append(slugs, s)
		}
		for _, s := range sys.Slugs {
			if s = strings.TrimSpace(s); s != "" {
				slugs = append(slugs, s)
			}
		}
		if len(slugs) == 0 {
			return nil, fmt.Errorf("talkgroups config %s: systems[%d] requires slug or slugs", path, si)
		}

		for _, slug := range slugs {
			sc := cat.systems[slug]
			if sc == nil {
				sc = &systemCatalog{
					byNum:      make(map[int]TalkgroupMeta),
					byKey:      make(map[string]TalkgroupMeta),
					groupOrder: make(map[string]int),
				}
				cat.systems[slug] = sc
			}
			for _, grp := range sys.Groups {
				grpName := strings.TrimSpace(grp.Name)
				if grpName != "" {
					if _, exists := sc.groupOrder[grpName]; !exists {
						sc.groupOrder[grpName] = sc.nextGroup
						sc.nextGroup++
					}
				}
				for _, entry := range grp.Talkgroups {
					key := strings.TrimSpace(entry.ChannelKey)
					if entry.Num <= 0 && key == "" {
						return nil, fmt.Errorf("talkgroups config %s: system %q group %q has entry without num or channel_key", path, slug, grpName)
					}
					effGroup := strings.TrimSpace(entry.Group)
					if effGroup == "" {
						effGroup = grpName
					}
					if effGroup != "" {
						if _, exists := sc.groupOrder[effGroup]; !exists {
							sc.groupOrder[effGroup] = sc.nextGroup
							sc.nextGroup++
						}
					}
					meta := TalkgroupMeta{
						Name:        strings.TrimSpace(entry.Name),
						Description: strings.TrimSpace(entry.Description),
						Group:       effGroup,
						Category:    strings.TrimSpace(entry.Category),
						Order:       sc.nextItem,
					}
					sc.nextItem++
					if entry.Num > 0 {
						sc.byNum[entry.Num] = meta
					}
					if key != "" {
						sc.byKey[key] = meta
					}
				}
			}
		}
	}

	return cat, nil
}

// Lookup finds operator-defined metadata for a talkgroup by system slug and number or channel key.
func (c *TalkgroupCatalog) Lookup(systemSlug string, tgNum int, channelKey string) (TalkgroupMeta, bool) {
	if c == nil {
		return TalkgroupMeta{}, false
	}
	sc := c.systems[systemSlug]
	if sc == nil {
		return TalkgroupMeta{}, false
	}
	if tgNum > 0 {
		if m, ok := sc.byNum[tgNum]; ok {
			return m, true
		}
	}
	if channelKey != "" {
		if m, ok := sc.byKey[channelKey]; ok {
			return m, true
		}
	}
	return TalkgroupMeta{}, false
}

// GroupRank returns the configured display order for a group within a system.
// Unconfigured groups return a large sentinel value so they sort after configured groups.
func (c *TalkgroupCatalog) GroupRank(systemSlug, groupName string) (int, bool) {
	if c == nil || groupName == "" {
		return 0, false
	}
	sc := c.systems[systemSlug]
	if sc == nil {
		return 0, false
	}
	rank, ok := sc.groupOrder[groupName]
	return rank, ok
}

func (s *Server) enrichTalkgroup(t *TalkgroupView) {
	if s.talkgroups == nil || t == nil {
		return
	}
	meta, ok := s.talkgroups.Lookup(t.SystemSlug, t.TalkgroupNum, t.ChannelKey)
	if !ok {
		return
	}
	if meta.Name != "" {
		t.AlphaTag = meta.Name
	}
	if meta.Description != "" {
		t.Description = meta.Description
	}
	if meta.Group != "" {
		t.Group = meta.Group
	}
	if meta.Category != "" {
		t.Category = meta.Category
	} else if t.Category == "" && meta.Group != "" {
		t.Category = meta.Group
	}
}

func (s *Server) enrichCall(c *CallView) {
	if s.talkgroups == nil || c == nil {
		return
	}
	meta, ok := s.talkgroups.Lookup(c.SystemSlug, c.TalkgroupNum, "")
	if !ok {
		return
	}
	if meta.Name != "" {
		c.TalkgroupLabel = meta.Name
	}
	if meta.Group != "" {
		c.Group = meta.Group
	}
	if meta.Category != "" {
		c.Category = meta.Category
	} else if c.Category == "" && meta.Group != "" {
		c.Category = meta.Group
	}
}

func (s *Server) enrichActivity(e *ActivityEventView) {
	if s.talkgroups == nil || e == nil {
		return
	}
	meta, ok := s.talkgroups.Lookup(e.SystemSlug, e.TalkgroupNum, "")
	if !ok {
		return
	}
	if meta.Name != "" {
		e.TalkgroupLabel = meta.Name
	}
	if meta.Group != "" {
		e.Group = meta.Group
	}
}

func (s *Server) enrichTalkgroupLabel(systemSlug string, tgNum int, channelKey, fallback string) string {
	if s.talkgroups == nil {
		return fallback
	}
	if meta, ok := s.talkgroups.Lookup(systemSlug, tgNum, channelKey); ok && meta.Name != "" {
		return meta.Name
	}
	return fallback
}

// sortTalkgroupsByCatalog orders talkgroups by system name, configured group order,
// catalog order, and talkgroup number when a catalog is loaded.
func sortTalkgroupsByCatalog(tgs []TalkgroupView, cat *TalkgroupCatalog) {
	if cat == nil || len(tgs) <= 1 {
		return
	}
	sort.SliceStable(tgs, func(i, j int) bool {
		a, b := tgs[i], tgs[j]
		if a.SystemName != b.SystemName {
			return a.SystemName < b.SystemName
		}
		ra, oka := cat.GroupRank(a.SystemSlug, a.Group)
		rb, okb := cat.GroupRank(b.SystemSlug, b.Group)
		if oka != okb {
			return oka
		}
		if oka && okb && ra != rb {
			return ra < rb
		}
		if a.Group != b.Group {
			if a.Group == "" {
				return false
			}
			if b.Group == "" {
				return true
			}
			return a.Group < b.Group
		}
		ma, moka := cat.Lookup(a.SystemSlug, a.TalkgroupNum, a.ChannelKey)
		mb, mokb := cat.Lookup(b.SystemSlug, b.TalkgroupNum, b.ChannelKey)
		if moka != mokb {
			return moka
		}
		if moka && mokb && ma.Order != mb.Order {
			return ma.Order < mb.Order
		}
		return a.TalkgroupNum < b.TalkgroupNum
	})
}
