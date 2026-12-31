package web

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	newsPageSize = 20
	newsMaxPage  = 1000000
)

type newsPeriodOption struct {
	Key   string
	Label string
}

var newsPeriodOptions = []newsPeriodOption{
	{Key: "recent", Label: "Active & recent"},
	{Key: "7d", Label: "Past 7 days"},
	{Key: "30d", Label: "Past 30 days"},
	{Key: "all", Label: "All time"},
}

var newsSeverityOptions = []string{"Critical", "High", "Moderate", "Low", "Unknown"}

type newsFilter struct {
	Query, From, Through string
	Period               string
	Category             string
	Severity             string
	Page                 int
}

func normalizeNewsPeriod(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "7d":
		return "7d"
	case "30d":
		return "30d"
	case "all":
		return "all"
	default:
		return "recent"
	}
}

func normalizeNewsSeverityFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical":
		return "Critical"
	case "high":
		return "High"
	case "moderate":
		return "Moderate"
	case "low":
		return "Low"
	case "unknown":
		return "Unknown"
	default:
		return ""
	}
}

func normalizeNewsSeverity(raw string) string {
	if s := normalizeNewsSeverityFilter(raw); s != "" {
		return s
	}
	return "Unknown"
}

func normalizeNewsStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "active":
		return "Active"
	case "closed":
		return "Closed"
	case "inactive":
		return "Inactive"
	default:
		if s := strings.TrimSpace(raw); s != "" {
			return s
		}
		return "Inactive"
	}
}

func normalizeNewsCategory(raw string) string {
	s := strings.Join(strings.Fields(raw), " ")
	if s == "" {
		return "Other"
	}
	return s
}

func newsCategoryTone(category string) int {
	c := normalizeNewsCategory(category)
	if strings.EqualFold(c, "Other") {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(c)))
	return int(h.Sum32()%6) + 1
}

func parseNewsFilter(r *http.Request) newsFilter {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(1, min(page, newsMaxPage))

	category := strings.Join(strings.Fields(q.Get("category")), " ")
	if len([]rune(category)) > 64 {
		category = string([]rune(category)[:64])
	}

	return newsFilter{
		Query: strings.TrimSpace(q.Get("q")), From: q.Get("from"), Through: q.Get("through"),
		Period:   normalizeNewsPeriod(q.Get("period")),
		Category: category,
		Severity: normalizeNewsSeverityFilter(q.Get("severity")),
		Page:     page,
	}
}

func (f newsFilter) HasFilters() bool {
	return f.CustomRange() || f.Query != "" || f.Category != "" || f.Severity != ""
}

func (f newsFilter) HasNonDefaultScope() bool {
	return normalizeNewsPeriod(f.Period) != "recent" || f.HasFilters()
}

const newsMinute = "2006-01-02T15:04"

func (f newsFilter) CustomRange() bool { return f.From != "" || f.Through != "" }

func (f newsFilter) validRange() bool {
	for _, raw := range []string{f.From, f.Through} {
		if raw != "" {
			if _, err := time.Parse(newsMinute, raw); err != nil {
				return false
			}
		}
	}
	return f.Through == "" || f.From <= f.Through
}

func (f newsFilter) PeriodLabel() string {
	if f.CustomRange() {
		return "Custom range"
	}
	p := normalizeNewsPeriod(f.Period)
	for _, opt := range newsPeriodOptions {
		if opt.Key == p {
			return opt.Label
		}
	}
	return "Active & recent"
}

func (f newsFilter) PeriodDescription() string {
	if f.CustomRange() {
		return "Stories by last radio activity, including the selected end minute."
	}
	switch normalizeNewsPeriod(f.Period) {
	case "7d":
		return "Stories with radio activity in the past 7 days."
	case "30d":
		return "Stories with radio activity in the past 30 days."
	case "all":
		return "Complete archive of radio stories."
	default:
		return "Active stories and reports from the past 24 hours."
	}
}

func (f newsFilter) buildURL(period, category, severity string, page int) string {
	q := url.Values{}
	if f.Query != "" {
		q.Set("q", f.Query)
	}
	if f.From != "" {
		q.Set("from", f.From)
	}
	if f.Through != "" {
		q.Set("through", f.Through)
	}
	p := normalizeNewsPeriod(period)
	if p != "recent" {
		q.Set("period", p)
	}
	if c := strings.TrimSpace(category); c != "" {
		q.Set("category", c)
	}
	if s := normalizeNewsSeverityFilter(severity); s != "" {
		q.Set("severity", s)
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if encoded := q.Encode(); encoded != "" {
		return "/news?" + encoded
	}
	return "/news"
}

func (f newsFilter) PageURL(page int) string {
	return f.buildURL(f.Period, f.Category, f.Severity, page)
}

func (f newsFilter) PeriodURL(period string) string {
	f.From, f.Through = "", ""
	return f.buildURL(period, f.Category, f.Severity, 1)
}

func (f newsFilter) CategoryURL(category string) string {
	return f.buildURL(f.Period, category, f.Severity, 1)
}

func (f newsFilter) ClearFiltersURL() string {
	return newsFilter{}.buildURL(f.Period, "", "", 1)
}

func buildNewsFilterSQL(f newsFilter) (whereSQL, orderSQL string, args []any) {
	var conds []string
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	switch {
	case f.CustomRange():
		orderSQL = "last_seen DESC, updated DESC, id DESC"
		if f.From != "" {
			start, _ := time.Parse(newsMinute, f.From)
			conds = append(conds, "last_seen >= "+arg(start))
		}
		if f.Through != "" {
			end, _ := time.Parse(newsMinute, f.Through)
			conds = append(conds, "last_seen < "+arg(end.Add(time.Minute)))
		}
	case normalizeNewsPeriod(f.Period) == "7d":
		conds = append(conds, "last_seen >= now() - interval '7 days'")
		orderSQL = "last_seen DESC, updated DESC, id DESC"
	case normalizeNewsPeriod(f.Period) == "30d":
		conds = append(conds, "last_seen >= now() - interval '30 days'")
		orderSQL = "last_seen DESC, updated DESC, id DESC"
	case normalizeNewsPeriod(f.Period) == "all":
		orderSQL = "last_seen DESC, updated DESC, id DESC"
	default:
		conds = append(conds, "(status = 'Active' OR last_seen >= now() - interval '24 hours')")
		orderSQL = "(status = 'Active') DESC, last_seen DESC, updated DESC, id DESC"
	}

	if f.Query != "" {
		term := arg(f.Query)
		conds = append(conds, "(strpos(lower(headline),lower("+term+"::text)) > 0 OR strpos(lower(summary),lower("+term+"::text)) > 0)")
	}
	if f.Category != "" {
		conds = append(conds, "category = "+arg(f.Category))
	}
	if sev := normalizeNewsSeverityFilter(f.Severity); sev != "" {
		conds = append(conds, "severity = "+arg(sev))
	}

	if len(conds) > 0 {
		whereSQL = "WHERE " + strings.Join(conds, " AND ")
	}
	return whereSQL, orderSQL, args
}

// formatNewsUnitLabel formats only explicitly observed radio/unit metadata without guessing identities.
func formatNewsUnitLabel(observedAlias, unitAlias, identityKind, identityValue string) string {
	observedAlias = strings.TrimSpace(observedAlias)
	unitAlias = strings.TrimSpace(unitAlias)
	identityKind = strings.TrimSpace(identityKind)
	identityValue = strings.TrimSpace(identityValue)

	alias := observedAlias
	if alias == "" {
		alias = unitAlias
	}
	if alias != "" && !(identityKind == "radio_id" && alias == identityValue) {
		return alias
	}
	if identityValue != "" {
		if identityKind == "radio_id" {
			return "Radio " + identityValue
		}
		return identityValue
	}
	return ""
}

type newsMeta struct {
	Status   string
	Category string
	Severity string
}

func (m newsMeta) DisplayStatus() string {
	return normalizeNewsStatus(m.Status)
}

func (m newsMeta) StatusClass() string {
	switch m.DisplayStatus() {
	case "Active":
		return "uvy-status uvy-status--active uvy-status--running"
	case "Closed":
		return "uvy-status uvy-status--info"
	default:
		return "uvy-status"
	}
}

func (m newsMeta) DisplaySeverity() string {
	return normalizeNewsSeverity(m.Severity)
}

func (m newsMeta) SeverityClass() string {
	switch m.DisplaySeverity() {
	case "Critical":
		return "sb-sev sb-sev--critical"
	case "High":
		return "sb-sev sb-sev--high"
	case "Moderate":
		return "sb-sev sb-sev--moderate"
	case "Low":
		return "sb-sev sb-sev--low"
	default:
		return "sb-sev sb-sev--unknown"
	}
}

func (m newsMeta) StorySeverityClass() string {
	switch m.DisplaySeverity() {
	case "Critical":
		return "sb-story--critical"
	case "High":
		return "sb-story--high"
	case "Moderate":
		return "sb-story--moderate"
	default:
		return ""
	}
}

func (m newsMeta) DisplayCategory() string {
	return normalizeNewsCategory(m.Category)
}

func (m newsMeta) CategoryClass() string {
	return fmt.Sprintf("sb-cat sb-cat--%d", newsCategoryTone(m.DisplayCategory()))
}

type newsGroupAttribution struct {
	GroupID    int64
	Name       string
	SystemName string
	Count      int
}

type newsUnitAttribution struct {
	UnitID *int64
	Label  string
	Count  int
}

type newsRevision struct {
	newsMeta
	Version   int
	Updated   time.Time
	Headline  string
	Summary   string
	IsCurrent bool
	IsInitial bool
	Changes   []string
}

type newsSource struct {
	Index         int
	Turn          int64
	Group         int64
	Number        int
	System        string
	SystemName    string
	Channel       string
	TalkgroupName string
	UnitID        *int64
	UnitLabel     string
	DurationMs    int
	Emergency     bool
	STTStatus     string
	Transcript    string
	Recorded      time.Time
}

func (x newsSource) AudioURL() string {
	if x.Turn <= 0 {
		return ""
	}
	return fmt.Sprintf("/audio/turns/%d", x.Turn)
}

func (x newsSource) DownloadURL() string {
	if x.Turn <= 0 {
		return ""
	}
	return fmt.Sprintf("/audio/turns/%d?download=1", x.Turn)
}

func (x newsSource) HasTranscript() bool {
	return strings.TrimSpace(x.Transcript) != ""
}

type newsArticle struct {
	ID       int64
	Posted   time.Time
	Updated  time.Time
	LastSeen time.Time
	Headline string
	Summary  string
	newsMeta

	HistoryCount int
	SourceCount  int
	Groups       []newsGroupAttribution
	Units        []newsUnitAttribution
	History      []newsRevision
	Sources      []newsSource
}

func (a newsArticle) ArticleURL() string {
	return fmt.Sprintf("/news/%d", a.ID)
}

func (a newsArticle) HistoryURL() string {
	return fmt.Sprintf("/news/%d/history", a.ID)
}

func (a newsArticle) MessagesURL() string {
	return fmt.Sprintf("/news/%d/messages", a.ID)
}

func (a newsArticle) TotalVersions() int {
	return max(a.HistoryCount, len(a.History)) + 1
}

func (a newsArticle) HasUpdates() bool {
	if a.HistoryCount > 0 || len(a.History) > 0 {
		return true
	}
	return !a.Posted.IsZero() && a.Updated.After(a.Posted.Add(time.Second))
}

func (a newsArticle) ShowLastSeen() bool {
	return !a.LastSeen.IsZero()
}

func (a newsArticle) PrimaryTimestamp() time.Time {
	if !a.Updated.IsZero() {
		return a.Updated
	}
	return a.Posted
}

const newsFeedAttributionCap = 3

func (a newsArticle) PreviewGroups() []newsGroupAttribution {
	if len(a.Groups) <= newsFeedAttributionCap {
		return a.Groups
	}
	return a.Groups[:newsFeedAttributionCap]
}

func (a newsArticle) ExtraGroupCount() int {
	if len(a.Groups) <= newsFeedAttributionCap {
		return 0
	}
	return len(a.Groups) - newsFeedAttributionCap
}

func (a newsArticle) PreviewUnits() []newsUnitAttribution {
	if len(a.Units) <= newsFeedAttributionCap {
		return a.Units
	}
	return a.Units[:newsFeedAttributionCap]
}

func (a newsArticle) ExtraUnitCount() int {
	if len(a.Units) <= newsFeedAttributionCap {
		return 0
	}
	return len(a.Units) - newsFeedAttributionCap
}

type newsFeedPage struct {
	Filter      newsFilter
	Periods     []newsPeriodOption
	Categories  []string
	Severities  []string
	Articles    []newsArticle
	Total       int64
	ActiveCount int64
	TotalPages  int
	Previous    int
	Next        int
	RangeStart  int
	RangeEnd    int
}

type newsArticlePage struct {
	Article   newsArticle
	Tab       string // "overview", "history", "messages"
	Revisions []newsRevision
}

func (p newsArticlePage) CategoryFilterURL() string {
	period := "recent"
	if p.Article.DisplayStatus() != "Active" && !p.Article.LastSeen.IsZero() && time.Since(p.Article.LastSeen) > 24*time.Hour {
		period = "all"
	}
	f := newsFilter{Period: period}
	return f.CategoryURL(p.Article.DisplayCategory())
}

// buildArticleRevisions merges the current article state and archived history (newest first)
// into a numbered version timeline with concise change annotations.
func buildArticleRevisions(a newsArticle) []newsRevision {
	total := len(a.History) + 1
	revs := make([]newsRevision, 0, total)

	current := newsRevision{
		newsMeta: newsMeta{
			Status:   a.DisplayStatus(),
			Category: a.DisplayCategory(),
			Severity: a.DisplaySeverity(),
		},
		Version:   total,
		Updated:   a.PrimaryTimestamp(),
		Headline:  a.Headline,
		Summary:   a.Summary,
		IsCurrent: true,
		IsInitial: total == 1,
	}
	revs = append(revs, current)

	for i, h := range a.History {
		ver := total - 1 - i
		revs = append(revs, newsRevision{
			newsMeta: newsMeta{
				Status:   h.DisplayStatus(),
				Category: h.DisplayCategory(),
				Severity: h.DisplaySeverity(),
			},
			Version:   ver,
			Updated:   h.Updated,
			Headline:  h.Headline,
			Summary:   h.Summary,
			IsInitial: ver == 1,
		})
	}

	for i := 0; i < len(revs)-1; i++ {
		newer := &revs[i]
		older := &revs[i+1]
		var changes []string
		if newer.DisplayStatus() != older.DisplayStatus() {
			changes = append(changes, fmt.Sprintf("Status: %s → %s", older.DisplayStatus(), newer.DisplayStatus()))
		}
		if newer.DisplaySeverity() != older.DisplaySeverity() {
			changes = append(changes, fmt.Sprintf("Severity: %s → %s", older.DisplaySeverity(), newer.DisplaySeverity()))
		}
		if newer.DisplayCategory() != older.DisplayCategory() {
			changes = append(changes, fmt.Sprintf("Category: %s → %s", older.DisplayCategory(), newer.DisplayCategory()))
		}
		if strings.TrimSpace(newer.Headline) != strings.TrimSpace(older.Headline) {
			changes = append(changes, "Headline edited")
		}
		if strings.TrimSpace(newer.Summary) != strings.TrimSpace(older.Summary) {
			changes = append(changes, "Summary updated")
		}
		newer.Changes = changes
	}
	return revs
}

func (s *Server) resolveNewsTalkgroupName(systemSlug string, number int, channelKey, alphaTag string) string {
	if s.talkgroups != nil {
		if m, ok := s.talkgroups.Lookup(systemSlug, number, channelKey); ok && m.Name != "" {
			return m.Name
		}
	}
	if name := strings.TrimSpace(alphaTag); name != "" {
		return name
	}
	if key := strings.TrimSpace(channelKey); key != "" {
		return key
	}
	return fmt.Sprintf("TG %d", number)
}

func (s *Server) handleNews(w http.ResponseWriter, r *http.Request) {
	filter := parseNewsFilter(r)
	if !filter.validRange() {
		http.Error(w, "Check the date range. Start must be at or before the end.", http.StatusBadRequest)
		return
	}
	feed, err := s.loadNewsFeed(r.Context(), filter)
	if err != nil {
		s.logger.Error("load news", "error", err)
		http.Error(w, "News unavailable", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "news.html", pageBase{
		Title:              "News — Squelchbeat",
		NavSection:         "news",
		IsStandaloneLayout: true,
		Data:               feed,
	})
}

func (s *Server) handleNewsArticle(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}

	rawTab := strings.ToLower(strings.TrimSpace(r.PathValue("tab")))
	if rawTab == "overview" {
		http.Redirect(w, r, fmt.Sprintf("/news/%d", id), http.StatusFound)
		return
	}
	if rawTab == "" {
		if qTab := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("tab"))); qTab != "" {
			rawTab = qTab
		}
	}

	tab := "overview"
	switch rawTab {
	case "", "overview":
		tab = "overview"
	case "history":
		tab = "history"
	case "messages":
		tab = "messages"
	default:
		http.NotFound(w, r)
		return
	}

	detail, err := s.loadNewsArticle(r.Context(), id, tab)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.logger.Error("load news article", "id", id, "tab", tab, "error", err)
		http.Error(w, "Article unavailable", http.StatusInternalServerError)
		return
	}

	title := fmt.Sprintf("%s — News — Squelchbeat", detail.Article.Headline)
	switch tab {
	case "history":
		title = fmt.Sprintf("Revision history — %s — Squelchbeat", detail.Article.Headline)
	case "messages":
		title = fmt.Sprintf("Linked messages — %s — Squelchbeat", detail.Article.Headline)
	}

	s.render(w, r, "news_detail.html", pageBase{
		Title:              title,
		NavSection:         "news",
		IsStandaloneLayout: true,
		Data:               detail,
	})
}

func (s *Server) loadNewsFeed(ctx context.Context, filter newsFilter) (newsFeedPage, error) {
	page := newsFeedPage{
		Filter:     filter,
		Periods:    newsPeriodOptions,
		Severities: newsSeverityOptions,
	}

	whereSQL, orderSQL, args := buildNewsFilterSQL(filter)

	countQuery := fmt.Sprintf(`SELECT COUNT(*), COUNT(*) FILTER (WHERE status = 'Active') FROM news_articles %s`, whereSQL)
	if err := s.pool.QueryRow(ctx, countQuery, args...).Scan(&page.Total, &page.ActiveCount); err != nil {
		return page, err
	}

	catRows, err := s.pool.Query(ctx, `SELECT DISTINCT category FROM news_articles WHERE category <> '' ORDER BY category ASC`)
	if err != nil {
		return page, err
	}
	cats, err := pgx.CollectRows(catRows, pgx.RowTo[string])
	if err != nil {
		return page, err
	}
	page.Categories = sortNewsCategories(cats, filter.Category)

	totalPages := int((page.Total + newsPageSize - 1) / newsPageSize)
	if totalPages < 1 {
		totalPages = 1
	}
	page.TotalPages = totalPages
	if filter.Page > 1 {
		page.Previous = min(filter.Page-1, totalPages)
	}

	offset := (filter.Page - 1) * newsPageSize
	listArgs := append(append([]any{}, args...), newsPageSize+1, offset)
	limParam := fmt.Sprintf("$%d", len(args)+1)
	offParam := fmt.Sprintf("$%d", len(args)+2)

	listQuery := fmt.Sprintf(`
		SELECT id, posted, updated, last_seen, status, headline, summary, category, severity
		FROM news_articles
		%s
		ORDER BY %s
		LIMIT %s OFFSET %s
	`, whereSQL, orderSQL, limParam, offParam)

	rows, err := s.pool.Query(ctx, listQuery, listArgs...)
	if err != nil {
		return page, err
	}
	articles, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (newsArticle, error) {
		var a newsArticle
		err := row.Scan(
			&a.ID, &a.Posted, &a.Updated, &a.LastSeen,
			&a.Status, &a.Headline, &a.Summary, &a.Category, &a.Severity,
		)
		return a, err
	})
	if err != nil {
		return page, err
	}

	if len(articles) > newsPageSize {
		page.Next = filter.Page + 1
		articles = articles[:newsPageSize]
	}

	if len(articles) > 0 {
		page.RangeStart = offset + 1
		page.RangeEnd = offset + len(articles)
	}
	page.Articles = articles
	if len(articles) == 0 {
		return page, nil
	}

	ids := make([]int64, 0, len(articles))
	index := make(map[int64]*newsArticle, len(articles))
	for i := range articles {
		ids = append(ids, articles[i].ID)
		index[articles[i].ID] = &articles[i]
	}

	histRows, err := s.pool.Query(ctx, `
		SELECT article_id, COUNT(*)
		FROM news_history
		WHERE article_id = ANY($1)
		GROUP BY article_id
	`, ids)
	if err != nil {
		return page, err
	}
	var artID int64
	var histCount int
	if _, err = pgx.ForEachRow(histRows, []any{&artID, &histCount}, func() error {
		if a := index[artID]; a != nil {
			a.HistoryCount = histCount
		}
		return nil
	}); err != nil {
		return page, err
	}

	srcRows, err := s.pool.Query(ctx, `
		SELECT n.article_id,
		       g.id,
		       g.talkgroup_num,
		       s.slug,
		       s.display_name,
		       g.channel_key,
		       g.alpha_tag,
		       t.unit_id,
		       t.observed_alias,
		       COALESCE(u.alias, ''),
		       COALESCE(u.identity_kind, ''),
		       COALESCE(u.identity_value, '')
		FROM news_sources n
		JOIN call_turns t ON t.id = n.turn_id
		JOIN talkgroups g ON g.id = t.talkgroup_id
		JOIN systems s ON s.id = g.system_id
		LEFT JOIN units u ON u.id = t.unit_id
		WHERE n.article_id = ANY($1)
		ORDER BY t.turn_started_at ASC, t.id ASC
	`, ids)
	if err != nil {
		return page, err
	}

	type groupKey struct {
		articleID int64
		groupID   int64
	}
	type unitKey struct {
		articleID int64
		unitID    int64
		label     string
	}
	groupPos := map[groupKey]int{}
	unitPos := map[unitKey]int{}

	var (
		groupID       int64
		tgNum         int
		sysSlug       string
		sysName       string
		channelKey    string
		alphaTag      string
		unitID        *int64
		observedAlias string
		unitAlias     string
		identityKind  string
		identityValue string
	)
	_, err = pgx.ForEachRow(srcRows, []any{
		&artID, &groupID, &tgNum, &sysSlug, &sysName, &channelKey, &alphaTag,
		&unitID, &observedAlias, &unitAlias, &identityKind, &identityValue,
	}, func() error {
		a := index[artID]
		if a == nil {
			return nil
		}
		a.SourceCount++

		tgName := s.resolveNewsTalkgroupName(sysSlug, tgNum, channelKey, alphaTag)
		gk := groupKey{articleID: artID, groupID: groupID}
		if pos, ok := groupPos[gk]; ok {
			a.Groups[pos].Count++
		} else {
			groupPos[gk] = len(a.Groups)
			a.Groups = append(a.Groups, newsGroupAttribution{
				GroupID:    groupID,
				Name:       tgName,
				SystemName: sysName,
				Count:      1,
			})
		}

		label := formatNewsUnitLabel(observedAlias, unitAlias, identityKind, identityValue)
		if label != "" {
			var uidVal int64
			var uidCopy *int64
			if unitID != nil && *unitID > 0 {
				uidVal = *unitID
				v := *unitID
				uidCopy = &v
			}
			uk := unitKey{articleID: artID, unitID: uidVal}
			if uidVal == 0 {
				uk.label = label
			}
			if pos, ok := unitPos[uk]; ok {
				a.Units[pos].Count++
			} else {
				unitPos[uk] = len(a.Units)
				a.Units = append(a.Units, newsUnitAttribution{
					UnitID: uidCopy,
					Label:  label,
					Count:  1,
				})
			}
		}
		return nil
	})
	return page, err
}

func sortNewsCategories(cats []string, selected string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range cats {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	if selected != "" && !seen[selected] {
		out = append(out, selected)
	}
	sort.Slice(out, func(i, j int) bool {
		aOther := strings.EqualFold(out[i], "Other")
		bOther := strings.EqualFold(out[j], "Other")
		if aOther != bOther {
			return !aOther
		}
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

func (s *Server) loadNewsArticle(ctx context.Context, id int64, tab string) (newsArticlePage, error) {
	detail := newsArticlePage{Tab: tab}
	var a newsArticle
	err := s.pool.QueryRow(ctx, `
		SELECT id, posted, updated, last_seen, status, headline, summary, category, severity
		FROM news_articles
		WHERE id = $1
	`, id).Scan(
		&a.ID, &a.Posted, &a.Updated, &a.LastSeen,
		&a.Status, &a.Headline, &a.Summary, &a.Category, &a.Severity,
	)
	if err != nil {
		return detail, err
	}

	histRows, err := s.pool.Query(ctx, `
		SELECT updated, status, headline, summary, category, severity
		FROM news_history
		WHERE article_id = $1
		ORDER BY updated DESC
	`, id)
	if err != nil {
		return detail, err
	}
	history, err := pgx.CollectRows(histRows, func(row pgx.CollectableRow) (newsRevision, error) {
		var v newsRevision
		err := row.Scan(&v.Updated, &v.Status, &v.Headline, &v.Summary, &v.Category, &v.Severity)
		return v, err
	})
	if err != nil {
		return detail, err
	}
	a.History = history
	a.HistoryCount = len(history)

	srcRows, err := s.pool.Query(ctx, `
		SELECT t.id,
		       g.id,
		       g.talkgroup_num,
		       s.slug,
		       s.display_name,
		       g.channel_key,
		       g.alpha_tag,
		       t.unit_id,
		       t.observed_alias,
		       COALESCE(u.alias, ''),
		       COALESCE(u.identity_kind, ''),
		       COALESCE(u.identity_value, ''),
		       t.cropped_duration_ms,
		       c.emergency,
		       t.stt_status,
		       t.transcript,
		       t.turn_started_at
		FROM news_sources n
		JOIN call_turns t ON t.id = n.turn_id
		JOIN calls c ON c.id = t.call_id
		JOIN talkgroups g ON g.id = t.talkgroup_id
		JOIN systems s ON s.id = g.system_id
		LEFT JOIN units u ON u.id = t.unit_id
		WHERE n.article_id = $1
		ORDER BY t.turn_started_at ASC, t.id ASC
	`, id)
	if err != nil {
		return detail, err
	}

	groupPos := map[int64]int{}
	type unitKey struct {
		unitID int64
		label  string
	}
	unitPos := map[unitKey]int{}

	var (
		x             newsSource
		alphaTag      string
		observedAlias string
		unitAlias     string
		identityKind  string
		identityValue string
	)
	_, err = pgx.ForEachRow(srcRows, []any{
		&x.Turn, &x.Group, &x.Number, &x.System, &x.SystemName, &x.Channel, &alphaTag,
		&x.UnitID, &observedAlias, &unitAlias, &identityKind, &identityValue,
		&x.DurationMs, &x.Emergency, &x.STTStatus, &x.Transcript, &x.Recorded,
	}, func() error {
		src := x
		if x.UnitID != nil && *x.UnitID > 0 {
			v := *x.UnitID
			src.UnitID = &v
		} else {
			src.UnitID = nil
		}
		src.Index = len(a.Sources) + 1
		src.TalkgroupName = s.resolveNewsTalkgroupName(src.System, src.Number, src.Channel, alphaTag)
		src.UnitLabel = formatNewsUnitLabel(observedAlias, unitAlias, identityKind, identityValue)
		a.Sources = append(a.Sources, src)

		if pos, ok := groupPos[src.Group]; ok {
			a.Groups[pos].Count++
		} else {
			groupPos[src.Group] = len(a.Groups)
			a.Groups = append(a.Groups, newsGroupAttribution{
				GroupID:    src.Group,
				Name:       src.TalkgroupName,
				SystemName: src.SystemName,
				Count:      1,
			})
		}

		if src.UnitLabel != "" {
			var uidVal int64
			if src.UnitID != nil {
				uidVal = *src.UnitID
			}
			uk := unitKey{unitID: uidVal}
			if uidVal == 0 {
				uk.label = src.UnitLabel
			}
			if pos, ok := unitPos[uk]; ok {
				a.Units[pos].Count++
			} else {
				unitPos[uk] = len(a.Units)
				a.Units = append(a.Units, newsUnitAttribution{
					UnitID: src.UnitID,
					Label:  src.UnitLabel,
					Count:  1,
				})
			}
		}
		return nil
	})
	if err != nil {
		return detail, err
	}
	a.SourceCount = len(a.Sources)

	detail.Article = a
	detail.Revisions = buildArticleRevisions(a)
	return detail, nil
}
