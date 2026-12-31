package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed static/* templates/*
var embeddedAssets embed.FS

// Server serves the uvy-design web UI, SSE live feed, and HTTP Range audio playback.
type Server struct {
	licenses       []license
	talkgroups     *TalkgroupCatalog
	pool           *pgxpool.Pool
	stores         *storage.Registry
	cfg            *config.Config
	logger         *slog.Logger
	version        string
	dispatcher     *FeedDispatcher
	sessionKey     []byte
	trustedProxies []*net.IPNet
	pages          map[string]*template.Template
}

// NewServer constructs a web Server.
func NewServer(pool *pgxpool.Pool, stores *storage.Registry, cfg *config.Config, version string, logger *slog.Logger) (*Server, error) {
	key, err := loadSessionKey(cfg.WebSessionKeyFile)
	if err != nil {
		return nil, err
	}

	s := &Server{
		pool:           pool,
		stores:         stores,
		cfg:            cfg,
		logger:         logger,
		version:        version,
		dispatcher:     NewFeedDispatcher(pool, logger),
		sessionKey:     key,
		trustedProxies: parseTrustedCIDRs(cfg.WebTrustedProxyCIDRs),
		pages:          make(map[string]*template.Template),
	}

	s.licenses, err = readLicenses(os.Getenv("SQUELCHBEAT_FCC_SITES"))
	if err != nil {
		return nil, err
	}
	s.talkgroups, err = LoadTalkgroupCatalog(cfg.TalkgroupsFile)
	if err != nil {
		return nil, err
	}
	if err := s.compileTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) compileTemplates() error {
	funcs := template.FuncMap{
		"fmtMHz": func(hz int64) string {
			if hz <= 0 {
				return "—"
			}
			return fmt.Sprintf("%.4f MHz", float64(hz)/1e6)
		},
		"fmtDur": func(ms int) string {
			if ms <= 0 {
				return "0.0s"
			}
			if ms < 60000 {
				return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
			}
			m := ms / 60000
			sec := (ms % 60000) / 1000
			return fmt.Sprintf("%dm %02ds", m, sec)
		},
		"fmtDur64": func(ms int64) string {
			if ms <= 0 {
				return "0s"
			}
			if ms < 60000 {
				return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
			}
			m := ms / 60000
			sec := (ms % 60000) / 1000
			return fmt.Sprintf("%dm %02ds", m, sec)
		},
		"fmtUTC": func(t time.Time) string {
			return t.UTC().Format("2006-01-02 15:04:05 UTC")
		},
		"fmtTimeShort": func(t time.Time) string {
			return t.UTC().Format("15:04:05")
		},
		"fmtISO": func(t time.Time) string {
			return t.UTC().Format(time.RFC3339)
		},
		"fmtISOOpt": func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		},
		"fmtOptTime": func(t *time.Time) string {
			if t == nil {
				return "Never"
			}
			return t.UTC().Format("2006-01-02 15:04:05 UTC")
		},
		"fmtAgo": func(t *time.Time) string {
			if t == nil {
				return "—"
			}
			d := time.Since(*t)
			switch {
			case d < time.Minute:
				return fmt.Sprintf("%ds ago", max(0, int(d.Seconds())))
			case d < time.Hour:
				return fmt.Sprintf("%dm ago", int(d.Minutes()))
			case d < 24*time.Hour:
				return fmt.Sprintf("%dh ago", int(d.Hours()))
			default:
				return fmt.Sprintf("%dd ago", int(d.Hours()/24))
			}
		},
		"toJSON": func(v any) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"statusClass": func(st string) string {
			switch st {
			case "online", "done", "clear", "recorded_clear", "running":
				return "sb-pill--ok"
			case "degraded", "pending", "mixed", "awaiting_upload", "in_window_started":
				return "sb-pill--warn"
			case "offline", "error", "encrypted", "missed_clear", "missed_unknown", "out_of_band":
				return "sb-pill--danger"
			default:
				return "sb-pill--info"
			}
		},
		"identiconHue": func(id string) int {
			var h uint32 = 2166136261
			for i := 0; i < len(id); i++ {
				h ^= uint32(id[i])
				h *= 16777619
			}
			return int(h % 360)
		},
		"initials": func(s string) string {
			s = strings.TrimSpace(s)
			if s == "" {
				return "?"
			}
			parts := strings.Fields(s)
			if len(parts) >= 2 {
				return strings.ToUpper(string(parts[0][0]) + string(parts[1][0]))
			}
			if len(s) >= 2 {
				return strings.ToUpper(s[:2])
			}
			return strings.ToUpper(s)
		},
	}

	pageNames := []string{
		"overview.html",
		"collectors.html",
		"coverage.html", "systems.html",
		"recordings.html",
		"talkgroups.html",
		"talkgroup_detail.html",
		"speakers.html",
		"speaker_detail.html",
		"activity.html",
		"chat.html",
		"settings.html",
		"news.html",
		"news_detail.html",
	}

	for _, name := range pageNames {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(
			embeddedAssets,
			"templates/layout.html",
			"templates/"+name,
		)
		if err != nil {
			return fmt.Errorf("parse template %s: %w", name, err)
		}
		s.pages[name] = t
	}
	return nil
}

// Routes constructs the HTTP handler mux.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Operational probes
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.pool.Ping(ctx); err != nil {
			http.Error(w, "database not ready", http.StatusServiceUnavailable)
			return
		}
		if err := s.stores.PingAll(ctx); err != nil {
			http.Error(w, "storage not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})

	// Static embedded assets
	staticSub, _ := fs.Sub(embeddedAssets, "static")
	staticFS := http.FileServer(http.FS(staticSub))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		staticFS.ServeHTTP(w, r)
	})))

	// Audio playback routes
	mux.HandleFunc("GET /audio/calls/{call_id}/{variant}", s.handleAudioCallVariant)
	mux.HandleFunc("HEAD /audio/calls/{call_id}/{variant}", s.handleAudioCallVariant)
	mux.HandleFunc("GET /audio/turns/{turn_id}", s.handleAudioTurn)
	mux.HandleFunc("HEAD /audio/turns/{turn_id}", s.handleAudioTurn)
	mux.HandleFunc("GET /audio/{blob_id}", s.handleAudioBlob)
	mux.HandleFunc("HEAD /audio/{blob_id}", s.handleAudioBlob)

	// Internal UI live endpoints (not a public REST API)
	mux.HandleFunc("GET /_ui/events", s.handleSSE)
	mux.HandleFunc("GET /_ui/chat/tg/{id}", s.handleUIChatTimelineJSON)
	mux.HandleFunc("GET /_ui/chat/channels", s.handleUIChatChannelsJSON)
	mux.HandleFunc("POST /_ui/actions/retranscribe", s.handleAdminReTranscribe)
	mux.HandleFunc("POST /_ui/actions/recrop", s.handleAdminReCrop)

	// Monitor / Operations pages
	mux.HandleFunc("GET /{$}", s.handleOverview)
	mux.HandleFunc("GET /radio/collectors", s.handleCollectors)
	mux.HandleFunc("GET /radio/systems", s.handleSystems)
	mux.HandleFunc("GET /radio/coverage", s.handleCoverage)
	mux.HandleFunc("GET /recordings", s.handleRecordings)
	mux.HandleFunc("GET /talkgroups", s.handleTalkgroups)
	mux.HandleFunc("GET /talkgroups/{id}", s.handleTalkgroupDetail)
	mux.HandleFunc("GET /speakers", s.handleSpeakers)
	mux.HandleFunc("GET /speakers/{id}", s.handleSpeakerDetail)
	mux.HandleFunc("GET /activity", s.handleActivity)

	// Chat workspace pages
	mux.HandleFunc("GET /chat", s.handleChat)
	mux.HandleFunc("GET /chat/tg/{id}", s.handleChatTalkgroup)
	mux.HandleFunc("GET /chat/speaker/{id}", s.handleChatSpeaker)

	// User settings page
	mux.HandleFunc("GET /settings", s.handleSettings)
	mux.HandleFunc("GET /news", s.handleNews)
	mux.HandleFunc("GET /news/{id}", s.handleNewsArticle)
	mux.HandleFunc("GET /news/{id}/{tab}", s.handleNewsArticle)

	return mux
}

// Run starts the SSE dispatcher and HTTP listener until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	go s.dispatcher.Run(ctx)

	srv := &http.Server{
		Addr:              s.cfg.WebAddr,
		Handler:           s.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := net.Listen("tcp", s.cfg.WebAddr)
	if err != nil {
		return fmt.Errorf("listen web %s: %w", s.cfg.WebAddr, err)
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("web server listening", "addr", s.cfg.WebAddr)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		s.logger.Info("shutting down web server")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}

type pageBase struct {
	Detail, Section    string
	Scope              map[string]string
	Title              string
	NavSection         string // "chat", "monitor", "recordings", "directory", "activity", "settings"
	SubTab             string
	IsChatLayout       bool
	IsStandaloneLayout bool
	SystemSlug         string
	Systems            []SystemSummary
	AdminEnabled       bool
	CSRFToken          string
	Version            string
	SSEQuery           string
	Data               any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, tmplName string, base pageBase) {
	t, ok := s.pages[tmplName]
	if !ok {
		http.Error(w, "template not found", http.StatusInternalServerError)
		return
	}
	base.Version = s.version
	if base.SubTab == "" {
		base.SubTab = base.NavSection
	}
	base.Section, _, _ = strings.Cut(base.Title, " — ")
	if base.SubTab == "overview" {
		base.Section = "Overview"
	}
	if strings.HasSuffix(tmplName, "_detail.html") {
		base.Detail = base.Section
	}
	base.Scope = map[string]string{}
	for _, key := range []string{"window", "state", "q", "multi", "dead", "region", "freq", "category"} {
		if value := r.URL.Query().Get(key); value != "" {
			base.Scope[key] = value
		}
	}
	_, base.AdminEnabled = s.adminActor(r)
	if base.AdminEnabled {
		base.CSRFToken = s.issueCSRFToken(w, r)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	layout := "layout.html"
	if base.IsChatLayout {
		w.Header().Add("Vary", "X-Chat-Feed")
		if r.Header.Get("X-Chat-Feed") == "1" {
			layout = "feed"
		}
	}
	if err := t.ExecuteTemplate(w, layout, base); err != nil {
		s.logger.Error("render template failed", "template", tmplName, "err", err)
	}
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	systems, _ := s.listSystems(ctx)
	stats, _ := s.loadOverviewStats(ctx, sysSlug)
	collectors, _ := s.listCollectors(ctx)
	recent, _, _ := s.listRecordings(ctx, RecordingsFilter{SystemSlug: sysSlug, Page: 1, PageSize: 10})

	s.render(w, r, "overview.html", pageBase{
		Title:      "Monitor — Squelchbeat",
		NavSection: "monitor",
		SubTab:     "overview",
		SystemSlug: sysSlug,
		Systems:    systems,
		Data: map[string]any{
			"Stats":      stats,
			"Collectors": collectors,
			"Recent":     recent,
		},
	})
}

func (s *Server) handleCollectors(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	systems, _ := s.listSystems(ctx)
	slug := r.URL.Query().Get("system")
	all, err := s.listCollectors(ctx)
	if err != nil {
		http.Error(w, "Receivers unavailable", 500)
		return
	}
	var collectors []CollectorView
	for _, c := range all {
		match := slug == ""
		for _, sys := range c.Systems {
			if sys.SystemSlug == slug {
				match = true
			}
		}
		if !match {
			continue
		}
		if err := s.receiverLoad(ctx, &c, slug); err != nil {
			s.logger.Warn("receiver load", "err", err)
		}
		collectors = append(collectors, c)
	}
	s.render(w, r, "collectors.html", pageBase{
		SystemSlug: slug,
		Title:      "Receivers — Squelchbeat",
		NavSection: "monitor",
		SubTab:     "collectors",
		Systems:    systems,
		Data: map[string]any{
			"Collectors": collectors,
		},
	})
}

func (s *Server) handleCoverage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	window := r.URL.Query().Get("window")
	if window != "6h" && window != "24h" && window != "7d" {
		window = "24h"
	}
	systems, _ := s.listSystems(ctx)
	freqs, buckets, err := s.loadCoverage(ctx, sysSlug, window)
	if err != nil {
		s.logger.Error("coverage", "err", err)
		http.Error(w, "Coverage unavailable", 500)
		return
	}

	s.render(w, r, "coverage.html", pageBase{
		Title:      "Coverage — Squelchbeat",
		NavSection: "monitor",
		SubTab:     "coverage",
		SystemSlug: sysSlug,
		Systems:    systems,
		Data: map[string]any{
			"Window":  window,
			"Freqs":   freqs,
			"Buckets": buckets,
		},
	})
}

func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	tgID, _ := strconv.ParseInt(q.Get("tg"), 10, 64)
	unitID, _ := strconv.ParseInt(q.Get("unit"), 10, 64)

	filter := RecordingsFilter{
		Query:       strings.TrimSpace(q.Get("q")),
		SystemSlug:  strings.TrimSpace(q.Get("system")),
		TGID:        tgID,
		Category:    strings.TrimSpace(q.Get("category")),
		UnitID:      unitID,
		MultiOnly:   q.Get("multi") == "1",
		IncludeDead: q.Get("dead") == "1",
		Page:        page,
		PageSize:    30,
	}

	systems, _ := s.listSystems(ctx)
	calls, total, _ := s.listRecordings(ctx, filter)
	var stats struct{ Done, Pending, Mean int64 }
	err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE stt_status='done'),
 count(*) FILTER(WHERE stt_status='pending' AND NOT is_dead_air),
 coalesce(round(avg(stt_ms) FILTER(WHERE stt_status='done')),0)::bigint
 FROM calls c JOIN systems s ON s.id=c.system_id WHERE started_at>=now()-interval '1 hour' AND ($1='' OR s.slug=$1)`, filter.SystemSlug).Scan(&stats.Done, &stats.Pending, &stats.Mean)
	if err != nil {
		s.logger.Error("stt statistics", "err", err)
	}
	totalPages := int((total + int64(filter.PageSize) - 1) / int64(filter.PageSize))
	if totalPages < 1 {
		totalPages = 1
	}

	s.render(w, r, "recordings.html", pageBase{
		Title:      "Recordings — Squelchbeat",
		NavSection: "recordings",
		SystemSlug: filter.SystemSlug,
		Systems:    systems,
		Data: map[string]any{
			"Filter": filter, "STT": stats, "HasStats": err == nil,
			"Calls":      calls,
			"Total":      total,
			"TotalPages": totalPages,
		},
	})
}

func (s *Server) handleTalkgroups(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	systems, _ := s.listSystems(ctx)
	tgs, _ := s.listTalkgroups(ctx, sysSlug, false, "")
	sortTalkgroupsByCatalog(tgs, s.talkgroups)

	s.render(w, r, "talkgroups.html", pageBase{
		Title:      "Talkgroups — Squelchbeat",
		NavSection: "directory",
		SubTab:     "talkgroups",
		SystemSlug: sysSlug,
		Systems:    systems,
		Data: map[string]any{
			"Talkgroups": tgs,
		},
	})
}

func (s *Server) handleTalkgroupDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tgID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || tgID <= 0 {
		http.NotFound(w, r)
		return
	}
	tg, err := s.getTalkgroup(ctx, tgID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	systems, _ := s.listSystems(ctx)
	events, _ := s.listActivity(ctx, "", tgID, 0, "", 40)
	recentCalls, _, _ := s.listRecordings(ctx, RecordingsFilter{TGID: tgID, Page: 1, PageSize: 15})

	s.render(w, r, "talkgroup_detail.html", pageBase{
		Title:      tg.DisplayTitle() + " — Squelchbeat",
		NavSection: "directory",
		SubTab:     "talkgroups",
		SystemSlug: tg.SystemSlug,
		Systems:    systems,
		Data: map[string]any{
			"Talkgroup": tg,
			"Events":    events,
			"Calls":     recentCalls,
		},
	})
}

func (s *Server) handleSpeakers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	systems, _ := s.listSystems(ctx)
	speakers, _ := s.listSpeakers(ctx, sysSlug, search)

	s.render(w, r, "speakers.html", pageBase{
		Title:      "Speakers — Squelchbeat",
		NavSection: "directory",
		SubTab:     "speakers",
		SystemSlug: sysSlug,
		Systems:    systems,
		Data: map[string]any{
			"Search":   search,
			"Speakers": speakers,
		},
	})
}

func (s *Server) handleSpeakerDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || uid <= 0 {
		http.NotFound(w, r)
		return
	}
	sp, tgs, turns, err := s.getSpeaker(ctx, uid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	systems, _ := s.listSystems(ctx)

	s.render(w, r, "speaker_detail.html", pageBase{
		Title:      sp.DisplayName() + " — Squelchbeat",
		NavSection: "directory",
		SubTab:     "speakers",
		SystemSlug: sp.SystemSlug,
		Systems:    systems,
		Data: map[string]any{
			"Speaker":    sp,
			"Talkgroups": tgs,
			"Turns":      turns,
		},
	})
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	tgID, _ := strconv.ParseInt(r.URL.Query().Get("tg"), 10, 64)
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	systems, _ := s.listSystems(ctx)
	freq, _ := strconv.ParseInt(r.URL.Query().Get("freq"), 10, 64)
	events, err := s.listActivity(ctx, sysSlug, tgID, freq, state, 120)
	if err != nil {
		s.logger.Error("activity", "err", err)
		http.Error(w, "Activity unavailable", 500)
		return
	}

	s.render(w, r, "activity.html", pageBase{
		Title:      "Activity — Squelchbeat",
		NavSection: "activity",
		SystemSlug: sysSlug,
		Systems:    systems,
		Data: map[string]any{
			"State": state, "Freq": freq,
			"TGID":   tgID,
			"Events": events,
		},
	})
}

type chatSubgroup struct {
	Name     string
	Channels []TalkgroupView
}

type chatGroup struct {
	SystemSlug string
	SystemName string
	Channels   []TalkgroupView
	Subgroups  []chatSubgroup
}

func groupChannels(tgs []TalkgroupView, catalog *TalkgroupCatalog) []chatGroup {
	var groups []chatGroup
	idx := make(map[string]int)
	for _, tg := range tgs {
		i, ok := idx[tg.SystemSlug]
		if !ok {
			i = len(groups)
			idx[tg.SystemSlug] = i
			groups = append(groups, chatGroup{
				SystemSlug: tg.SystemSlug,
				SystemName: tg.SystemName,
			})
		}
		groups[i].Channels = append(groups[i].Channels, tg)
	}

	for gi := range groups {
		g := &groups[gi]
		hasNamedGroup := false
		for _, ch := range g.Channels {
			if ch.Group != "" {
				hasNamedGroup = true
				break
			}
		}
		if !hasNamedGroup {
			continue
		}

		var subs []chatSubgroup
		subIdx := make(map[string]int)
		for _, ch := range g.Channels {
			name := ch.Group
			if name == "" {
				name = "Other"
			}
			si, ok := subIdx[name]
			if !ok {
				si = len(subs)
				subIdx[name] = si
				subs = append(subs, chatSubgroup{Name: name})
			}
			subs[si].Channels = append(subs[si].Channels, ch)
		}

		sort.SliceStable(subs, func(i, j int) bool {
			ni, nj := subs[i].Name, subs[j].Name
			if ni == "Other" && nj != "Other" {
				return false
			}
			if nj == "Other" && ni != "Other" {
				return true
			}
			ri, oki := catalog.GroupRank(g.SystemSlug, ni)
			rj, okj := catalog.GroupRank(g.SystemSlug, nj)
			if oki != okj {
				return oki
			}
			if oki && okj && ri != rj {
				return ri < rj
			}
			return ni < nj
		})

		for si := range subs {
			if subs[si].Name == "Other" {
				continue
			}
			sort.SliceStable(subs[si].Channels, func(i, j int) bool {
				a, b := subs[si].Channels[i], subs[si].Channels[j]
				ma, oka := catalog.Lookup(a.SystemSlug, a.TalkgroupNum, a.ChannelKey)
				mb, okb := catalog.Lookup(b.SystemSlug, b.TalkgroupNum, b.ChannelKey)
				if oka != okb {
					return oka
				}
				if oka && okb && ma.Order != mb.Order {
					return ma.Order < mb.Order
				}
				return a.TalkgroupNum < b.TalkgroupNum
			})
		}

		g.Subgroups = subs
	}

	return groups
}

const (
	timeFormatCookieName    = "sb-time-format"
	hideEncryptedCookieName = "sb-hide-encrypted"
)

func readTimeFormatCookie(r *http.Request) string {
	if r == nil {
		return "local-12"
	}
	c, err := r.Cookie(timeFormatCookieName)
	if err != nil {
		return "local-12"
	}
	switch c.Value {
	case "local-12", "local-24", "utc":
		return c.Value
	default:
		return "local-12"
	}
}

func readHideEncryptedCookie(r *http.Request) bool {
	if r == nil {
		return true
	}
	c, err := r.Cookie(hideEncryptedCookieName)
	if err != nil {
		return true
	}
	v := strings.TrimSpace(strings.ToLower(c.Value))
	return v != "0" && v != "false"
}

func isEncryptedChannel(tg TalkgroupView) bool {
	if strings.EqualFold(tg.CryptoClass, "encrypted") {
		return true
	}
	if tg.EncryptedEventCount > tg.ClearCallCount {
		return true
	}
	title := strings.ToLower(tg.DisplayTitle())
	return strings.Contains(title, "(enc)") || strings.Contains(title, "(enc?)")
}

func filterNonEncryptedChannels(tgs []TalkgroupView) []TalkgroupView {
	if len(tgs) == 0 {
		return tgs
	}
	out := make([]TalkgroupView, 0, len(tgs))
	for _, tg := range tgs {
		if !isEncryptedChannel(tg) {
			out = append(out, tg)
		}
	}
	return out
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "Cookie")
	s.render(w, r, "settings.html", pageBase{
		Title:              "Settings — Squelchbeat",
		NavSection:         "settings",
		IsStandaloneLayout: true,
		Data: map[string]any{
			"TimeFormat":    readTimeFormatCookie(r),
			"HideEncrypted": readHideEncryptedCookie(r),
			"Now":           time.Now().UTC(),
		},
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	s.renderChatPage(w, r, 0, 0)
}

func (s *Server) handleChatTalkgroup(w http.ResponseWriter, r *http.Request) {
	tgID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || tgID <= 0 {
		http.NotFound(w, r)
		return
	}
	s.renderChatPage(w, r, tgID, 0)
}

func (s *Server) handleChatSpeaker(w http.ResponseWriter, r *http.Request) {
	uid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || uid <= 0 {
		http.NotFound(w, r)
		return
	}
	s.renderChatPage(w, r, 0, uid)
}

func (s *Server) renderChatPage(w http.ResponseWriter, r *http.Request, tgID int64, speakerID int64) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	window := r.URL.Query().Get("window")
	if window != "6h" && window != "24h" && window != "7d" && window != "all" {
		window = "24h"
	}
	queryWin := window
	if queryWin == "all" {
		queryWin = ""
	}

	w.Header().Add("Vary", "Cookie")
	hideEncrypted := readHideEncryptedCookie(r)

	var tgs []TalkgroupView
	if r.Header.Get("X-Chat-Feed") != "1" || (tgID == 0 && speakerID == 0) {
		var err error
		tgs, err = s.listTalkgroups(ctx, sysSlug, true, queryWin)
		if err == nil && hideEncrypted {
			tgs = filterNonEncryptedChannels(tgs)
		}
		if err == nil && len(tgs) == 0 && queryWin != "" {
			// Fall back to all-time active chat channels so sidebar isn't empty on fresh deployments.
			tgs, _ = s.listTalkgroups(ctx, sysSlug, true, "")
			if hideEncrypted {
				tgs = filterNonEncryptedChannels(tgs)
			}
		}
	}
	groups := groupChannels(tgs, s.talkgroups)

	var activeTG *TalkgroupView
	var items []ChatTimelineItem
	var nextCursor string
	var feedCursor int64
	var activeSpeaker *SpeakerView
	var speakerTGs []TalkgroupView

	if tgID > 0 {
		tg, err := s.getTalkgroup(ctx, tgID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		activeTG = tg
		var before *ChatCursor
		if c := r.URL.Query().Get("before"); c != "" {
			before, _ = decodeChatCursor(c)
		}
		items, nextCursor, feedCursor, _ = s.loadChatTimeline(ctx, tgID, before, 60)
	} else if speakerID > 0 {
		sp, stgs, sturns, err := s.getSpeaker(ctx, speakerID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		activeSpeaker = sp
		speakerTGs = stgs
		items = sturns
	}

	title := "Chat — Squelchbeat"
	sseQuery := ""
	if activeTG != nil {
		title = "# " + activeTG.DisplayTitle() + " — Squelchbeat"
		sseQuery = fmt.Sprintf("?tg_id=%d&cursor=%d", activeTG.ID, feedCursor)
	} else if activeSpeaker != nil {
		title = activeSpeaker.DisplayName() + " — Squelchbeat"
	}

	s.render(w, r, "chat.html", pageBase{
		Title:        title,
		NavSection:   "chat",
		IsChatLayout: true,
		SystemSlug:   sysSlug,

		SSEQuery: sseQuery,
		Data: map[string]any{
			"Window":        window,
			"Groups":        groups,
			"ActiveTG":      activeTG,
			"ActiveSpeaker": activeSpeaker,
			"SpeakerTGs":    speakerTGs,
			"Items":         items,
			"NextCursor":    nextCursor,
			"FeedCursor":    feedCursor,
		},
	})
}

func (s *Server) handleUIChatTimelineJSON(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tgID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || tgID <= 0 {
		http.NotFound(w, r)
		return
	}
	tg, err := s.getTalkgroup(ctx, tgID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var before *ChatCursor
	if c := r.URL.Query().Get("before"); c != "" {
		before, _ = decodeChatCursor(c)
	}
	items, nextCursor, feedCursor, err := s.loadChatTimeline(ctx, tgID, before, 60)
	if err != nil {
		http.Error(w, "query failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"talkgroup":   tg,
		"items":       items,
		"next_cursor": nextCursor,
		"feed_cursor": feedCursor,
	})
}

func (s *Server) handleUIChatChannelsJSON(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sysSlug := strings.TrimSpace(r.URL.Query().Get("system"))
	window := r.URL.Query().Get("window")
	if window == "all" {
		window = ""
	}
	tgs, err := s.listTalkgroups(ctx, sysSlug, true, window)
	if err != nil {
		http.Error(w, "query failed", http.StatusInternalServerError)
		return
	}
	if readHideEncryptedCookie(r) {
		tgs = filterNonEncryptedChannels(tgs)
	}
	w.Header().Add("Vary", "Cookie")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"channels": tgs})
}
