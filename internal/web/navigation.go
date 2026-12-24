package web

import (
	"net/url"
	"strconv"
)

// PageURL retains the archive scope when moving between result pages.
func (f RecordingsFilter) PageURL(page int) string {
	q := url.Values{}
	if page < 1 {
		page = 1
	}
	q.Set("page", strconv.Itoa(page))
	for key, value := range map[string]string{"q": f.Query, "system": f.SystemSlug, "category": f.Category} {
		if value != "" {
			q.Set(key, value)
		}
	}
	if f.TGID > 0 {
		q.Set("tg", strconv.FormatInt(f.TGID, 10))
	}
	if f.UnitID > 0 {
		q.Set("unit", strconv.FormatInt(f.UnitID, 10))
	}
	if f.MultiOnly {
		q.Set("multi", "1")
	}
	if f.IncludeDead {
		q.Set("dead", "1")
	}
	return "/recordings?" + q.Encode()
}
