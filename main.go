// Command mon-ngepet-be is the Go API for the mon-ngepet web dashboard.
// Spec: docs/specs/2026-11-27-web-dashboard-design.md. Contract: openapi.yaml.
package main

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type app struct {
	db        *pgxpool.Pool
	botToken  string
	publicURL string // WEB_PUBLIC_URL, also the only accepted Origin for mutations
	minSample int
	market    *market
	news      *news
	login     *rateLimiter
	session   func(ctx context.Context, sid string) (*user, error) // nil = dbSession; tests stub it
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func must(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("missing env %s", k)
	}
	return v
}

func main() {
	time.Local = time.UTC // pgx hands back time.Local; every timestamp leaves the API as UTC
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dbURI(must("GOLD_JOURNAL_URI")))
	if err != nil {
		log.Fatalf("GOLD_JOURNAL_URI: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC" // JSON timestamps leave as UTC
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := checkTables(ctx, db); err != nil {
		log.Fatal(err)
	}
	minSample, _ := strconv.Atoi(env("WEB_MIN_SAMPLE", "10"))
	a := &app{
		db:        db,
		botToken:  must("TELEGRAM_BOT_TOKEN"),
		publicURL: originURL(must("WEB_PUBLIC_URL")),
		minSample: minSample,
		login:     newRateLimiter(10),
	}
	if id := os.Getenv("WEB_OWNER_TELEGRAM_ID"); id != "" {
		if err := bootstrapOwner(ctx, db, id); err != nil {
			log.Fatal(err)
		}
	}
	a.market = newMarket(env("BIQUOTE_BASE", "https://biquote.io"), env("REC_DIR", "/bot-var/v4/rec"))
	go a.market.run(ctx)
	a.news = newNews(a.market.base)

	addr := ":" + env("PORT", "8080")
	log.Printf("listening on %s", addr)
	// No WriteTimeout: /market/stream is a long-lived SSE response.
	srv := &http.Server{Addr: addr, Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// originURL normalises WEB_PUBLIC_URL to the exact form browsers send in Origin: no stray
// whitespace or \r (a .env edited on Windows), no quotes, no trailing slash.
func originURL(s string) string {
	return strings.TrimRight(strings.Trim(strings.TrimSpace(s), `"'`), "/")
}

// dbURI percent-encodes a password containing a raw "@" (node-postgres accepts that, pgx doesn't):
// everything between "://" and the last "@" of the authority is the userinfo.
func dbURI(u string) string {
	i := strings.Index(u, "://")
	if i < 0 {
		return u
	}
	rest := u[i+3:]
	end := strings.IndexAny(rest, "/?")
	if end < 0 {
		end = len(rest)
	}
	at := strings.LastIndex(rest[:end], "@")
	if at < 0 || !strings.Contains(rest[:at], "@") {
		return u
	}
	info := rest[:at]
	user, pass, _ := strings.Cut(info, ":")
	return u[:i+3] + url.UserPassword(user, pass).String() + rest[at:]
}

// requiredTables maps each table the API reads to the trading-analysis migration that creates it.
// web.signal_review stands in for the whole 2026-11-30 migration (signals.bias, bot_settings.muted_modes).
var requiredTables = map[string]string{
	"public.signals": "2026-11-27-web.sql", "public.bot_config": "2026-11-27-web.sql", "public.bot_config_v4": "2026-11-27-web.sql",
	"public.bot_command": "2026-11-27-web.sql", "public.bot_heartbeat": "2026-11-27-web.sql", "public.bot_settings": "2026-11-27-web.sql",
	"web.users": "2026-11-27-web.sql", "web.sessions": "2026-11-27-web.sql", "web.audit_log": "2026-11-27-web.sql",
	"web.signal_review": "2026-11-30-v4-mode-topics.sql", "web.chart_drawings": "2026-12-01-chart-drawings.sql",
	"web.news_brief": "2026-12-05-news-brief.sql",
}

// The BE never runs DDL (migrations live in trading-analysis); it refuses to start without them.
func checkTables(ctx context.Context, db *pgxpool.Pool) error {
	for t, mig := range requiredTables {
		var ok bool
		if err := db.QueryRow(ctx, "select to_regclass($1) is not null", t).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return &missingTable{t, mig}
		}
	}
	return nil
}

type missingTable struct{ name, migration string }

func (m *missingTable) Error() string {
	return "table " + m.name + " missing: apply trading-analysis db/migrations/" + m.migration
}

func bootstrapOwner(ctx context.Context, db *pgxpool.Pool, id string) error {
	_, err := db.Exec(ctx, `insert into web.users (telegram_id, display_name, role) values ($1::bigint, 'owner', 'owner')
		on conflict (telegram_id) do update set role = 'owner', active = true`, id)
	return err
}

func (a *app) routes() http.Handler {
	m := http.NewServeMux()
	v, op, ow := roleViewer, roleOperator, roleOwner
	h := func(pattern string, min int, f func(http.ResponseWriter, *http.Request, *user)) {
		method, path, _ := strings.Cut(pattern, " ")
		m.Handle(method+" /api/v1"+path, a.authed(min, f))
	}
	m.HandleFunc("POST /api/v1/auth/telegram", a.handleLogin)
	h("POST /auth/logout", v, a.handleLogout)
	h("GET /me", v, func(w http.ResponseWriter, _ *http.Request, u *user) { writeJSON(w, 200, u) })
	h("GET /status", v, a.handleStatus)
	h("GET /signals", v, a.handleSignals)
	h("GET /signals/{id}", v, a.handleSignal)
	h("GET /signals.csv", v, a.handleSignalsCSV)
	h("PUT /signals/{id}/review", op, a.handlePutReview)
	h("DELETE /signals/{id}/review", op, a.handleDeleteReview)
	h("GET /chart/drawings", v, a.handleListDrawings)
	h("PUT /chart/drawings/{id}", op, a.handlePutDrawing)
	h("DELETE /chart/drawings/{id}", op, a.handleDeleteDrawing)
	h("GET /performance/summary", v, a.handleSummary)
	h("GET /performance/equity", v, a.handleEquity)
	h("GET /performance/breakdown", v, a.handleBreakdown)
	h("GET /performance/calendar", v, a.handleCalendar)
	h("GET /configs", v, a.handleConfigs)
	h("GET /configs/v4/editable", v, a.handleEditable)
	h("GET /configs/{version}/{id}", v, a.handleConfig)
	h("POST /commands", op, a.handleCreateCommand)
	h("GET /commands", v, a.handleCommands)
	h("GET /commands/{id}", v, a.handleCommand)
	h("GET /market/bars", v, a.handleBars)
	h("GET /market/stream", v, a.handleStream)
	h("GET /news/calendar", v, a.handleNewsCalendar)
	h("GET /news/briefs/{id}", v, a.handleNewsBrief)
	h("GET /users", ow, a.handleUsers)
	h("POST /users", ow, a.handleCreateUser)
	h("PATCH /users/{telegram_id}", ow, a.handleUpdateUser)
	h("GET /audit", ow, a.handleAudit)
	m.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) { apiError(w, 404, "not_found", "no such endpoint") })
	return m
}
