package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	modes   = []string{"safe", "moderate", "aggressive"}
	engines = []string{"smc", "structure", "fib"}
	wib     = time.FixedZone("WIB", 7*3600)
)

const wibDate = "(s.created_at at time zone 'Asia/Jakarta')"

func oneOf(v string, set ...string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// scope is the shared read scope (spec §7.1): exactly one source, optionally one mode.
type scope struct {
	Source   string  `json:"source"`
	Mode     *string `json:"mode"`
	ConfigID *int    `json:"config_id"`
	Engine   *string `json:"engine"`
	Shadow   bool    `json:"shadow"`
	From     *string `json:"from"`
	To       *string `json:"to"`
}

func (s scope) v4() bool { return s.Source == "bot-v4" }

// cfgCol is the config FK column for the scope's source.
func (s scope) cfgCol() string {
	if s.v4() {
		return "s.config_v4_id"
	}
	return "s.config_id"
}

func parseScope(q url.Values, needMode bool) (scope, error) {
	s := scope{Source: q.Get("source")}
	switch {
	case s.Source == "":
		return s, bad("missing_scope", "source is required")
	case !oneOf(s.Source, "bot-v3", "bot-v4"):
		return s, bad("invalid_param", "source must be bot-v3 or bot-v4")
	}
	if m := q.Get("mode"); m != "" {
		if !oneOf(m, modes...) {
			return s, bad("invalid_param", "mode must be safe, moderate or aggressive")
		}
		s.Mode = &m
	} else if needMode {
		return s, bad("missing_scope", "source and mode are required")
	}
	if c := q.Get("config_id"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil {
			return s, bad("invalid_param", "config_id must be an integer")
		}
		s.ConfigID = &n
	}
	if e := q.Get("engine"); e != "" {
		if !s.v4() {
			return s, bad("v4_only", "engine is a bot-v4 filter")
		}
		if !oneOf(e, engines...) {
			return s, bad("invalid_param", "engine must be smc, structure or fib")
		}
		s.Engine = &e
	}
	switch q.Get("shadow") {
	case "", "false":
	case "true":
		if !s.v4() {
			return s, bad("v4_only", "shadow is a bot-v4 filter")
		}
		s.Shadow = true
	default:
		return s, bad("invalid_param", "shadow must be true or false")
	}
	for _, p := range []struct {
		name string
		dst  **string
	}{{"from", &s.From}, {"to", &s.To}} {
		if v := q.Get(p.name); v != "" {
			if _, err := time.Parse(time.DateOnly, v); err != nil {
				return s, bad("invalid_param", p.name+" must be YYYY-MM-DD")
			}
			*p.dst = &v
		}
	}
	return s, nil
}

// where collects SQL conditions with numbered args.
type where struct {
	conds []string
	args  []any
}

// add appends cond, replacing each "?" with the next placeholder for v.
func (w *where) add(cond string, v ...any) {
	for _, x := range v {
		w.args = append(w.args, x)
		cond = strings.Replace(cond, "?", "$"+strconv.Itoa(len(w.args)), 1)
	}
	w.conds = append(w.conds, cond)
}

func (w *where) sql() string { return strings.Join(w.conds, " and ") }

// filter returns the conditions for a scope over signals aliased s.
func (s scope) filter() *where {
	w := &where{}
	w.add("s.source = ?", s.Source)
	if s.Mode != nil {
		w.add("s.mode = ?", *s.Mode)
	}
	if s.ConfigID != nil {
		w.add(s.cfgCol()+" = ?", *s.ConfigID)
	}
	if s.Engine != nil {
		w.add("s.engine = ?", *s.Engine)
	}
	w.add("coalesce(s.shadow, false) = ?", s.Shadow)
	if s.From != nil {
		w.add(wibDate+"::date >= ?::date", *s.From)
	}
	if s.To != nil {
		w.add(wibDate+"::date <= ?::date", *s.To)
	}
	return w
}

// signalFilter adds the list-only filters (status, outcome, direction) to the scope.
func signalFilter(q url.Values) (*where, scope, error) {
	s, err := parseScope(q, false)
	if err != nil {
		return nil, s, err
	}
	w := s.filter()
	switch st := q.Get("status"); st {
	case "":
	case "open":
		w.add("s.status in ('pending', 'triggered')")
	case "pending", "triggered", "closed", "cancelled":
		w.add("s.status = ?", st)
	default:
		return nil, s, bad("invalid_param", "bad status")
	}
	if o := q.Get("outcome"); o != "" {
		if !oneOf(o, "win", "loss", "breakeven", "partial", "tp1", "tp2", "tp3", "tp4") {
			return nil, s, bad("invalid_param", "bad outcome")
		}
		w.add("s.outcome = ?", o)
	}
	if d := q.Get("direction"); d != "" {
		if !oneOf(d, "long", "short") {
			return nil, s, bad("invalid_param", "direction must be long or short")
		}
		w.add("s.direction = ?", d)
	}
	if rv := q.Get("review"); rv != "" {
		if !s.v4() {
			return nil, s, bad("v4_only", "review is a bot-v4 filter")
		}
		switch rv {
		case "valid", "invalid":
			w.add("exists (select 1 from web.signal_review r where r.signal_id = s.id and r.verdict = ?)", rv)
		case "none":
			w.add("not exists (select 1 from web.signal_review r where r.signal_id = s.id)")
		default:
			return nil, s, bad("invalid_param", "review must be valid, invalid or none")
		}
	}
	if b := q.Get("d1_bias"); b != "" {
		if !s.v4() {
			return nil, s, bad("v4_only", "d1_bias is a bot-v4 filter")
		}
		// Rows without a D1 bias (older rows, or no structure) match neither side.
		with := "((s.direction = 'long' and s.bias->>'D1' = 'up') or (s.direction = 'short' and s.bias->>'D1' = 'dn'))"
		against := "((s.direction = 'long' and s.bias->>'D1' = 'dn') or (s.direction = 'short' and s.bias->>'D1' = 'up'))"
		switch b {
		case "with":
			w.add(with)
		case "against":
			w.add(against)
		default:
			return nil, s, bad("invalid_param", "d1_bias must be with or against")
		}
	}
	return w, s, nil
}

// signalCols is the Signal list shape (openapi Signal) over signals aliased s.
// v4 tp_hits are {k, at: unix seconds}; v3 has only tp1_at.
const signalCols = `s.id, s.created_at, s.source, s.mode,
	case when s.source = 'bot-v4' then s.config_v4_id else s.config_id end as config_id,
	case when s.source = 'bot-v4' then s.engine end as engine,
	coalesce(s.shadow, false) as shadow, s.direction, s.timeframe,
	s.entry_price as entry, s.sl_price as sl, s.tp_price as tp1, s.tp2_price as tp2, s.tp3_price as tp3, s.tp4_price as tp4,
	s.status, s.outcome, s.triggered_at, s.closed_at, s.exit_price, s.r_net,
	case when s.source = 'bot-v4' then s.r_net_v3 end as r_net_v3, s.pnl_pips,
	case when s.source = 'bot-v4' then coalesce((select json_agg(json_build_object('k', (h->>'k')::int, 'at', to_timestamp((h->>'at')::float8)) order by (h->>'k')::int)
		from jsonb_array_elements(coalesce(s.tp_hits, '[]')) h), '[]')
	else case when s.tp1_at is null then '[]'::json else json_build_array(json_build_object('k', 1, 'at', s.tp1_at)) end end as tp_hits,
	s.shadow_reason, s.notes,
	case when s.source = 'bot-v4' then s.bias end as bias,
	(select json_build_object('verdict', r.verdict, 'note', r.note, 'reviewed_by', r.reviewed_by,
		'reviewer_name', u.display_name, 'reviewed_at', r.reviewed_at)
		from web.signal_review r left join web.users u on u.telegram_id = r.reviewed_by where r.signal_id = s.id) as review`

func (a *app) handleSignals(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	f, _, err := signalFilter(q)
	if err != nil {
		fail(w, err)
		return
	}
	limit, err := intParam(r, "limit", 50, 1, 500)
	if err != nil {
		fail(w, err)
		return
	}
	c, err := decodeCursor(q.Get("cursor"))
	if err != nil {
		fail(w, err)
		return
	}
	if c != nil {
		f.add("(s.created_at, s.id) < (?, ?)", c.C, c.I)
	}
	f.args = append(f.args, limit+1)
	rows, err := a.db.Query(r.Context(), fmt.Sprintf(`select x.id, x.created_at, row_to_json(x) from (select %s from signals s
		where %s order by s.created_at desc, s.id desc limit $%d) x`, signalCols, f.sql(), len(f.args)), f.args...)
	if err != nil {
		fail(w, err)
		return
	}
	items, next, err := page(rows, limit)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next})
}

func (a *app) handleSignal(w http.ResponseWriter, r *http.Request, _ *user) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		apiError(w, 404, "not_found", "no such signal")
		return
	}
	var raw json.RawMessage
	err = a.db.QueryRow(r.Context(), `select row_to_json(x) from (select `+signalCols+`,
		s.mfe_pips, s.mae_pips, s.rr_planned, s.entry_reason, s.sl_reason,
		case when s.source = 'bot-v4' then s.confluence end as confluence, s.setup, s.tg_message_id, s.poi_identity
		from signals s where s.id = $1 and s.source in ('bot-v3', 'bot-v4')) x`, id).Scan(&raw)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}

const csvMax = 10000

var csvHeader = []string{"id", "created_at", "source", "mode", "config_id", "engine", "shadow", "direction", "timeframe",
	"entry", "sl", "tp1", "tp2", "tp3", "tp4", "status", "outcome", "triggered_at", "closed_at", "exit_price",
	"r_net", "r_net_v3", "pnl_pips", "mfe_pips", "mae_pips", "shadow_reason", "notes"}

func (a *app) handleSignalsCSV(w http.ResponseWriter, r *http.Request, u *user) {
	ctx := r.Context()
	f, _, err := signalFilter(r.URL.Query())
	if err != nil {
		fail(w, err)
		return
	}
	var n int
	if err := a.db.QueryRow(ctx, "select count(*) from signals s where "+f.sql(), f.args...).Scan(&n); err != nil {
		fail(w, err)
		return
	}
	if n > csvMax {
		apiError(w, 400, "too_many_rows", fmt.Sprintf("%d rows match, the limit is %d: narrow the filter", n, csvMax))
		return
	}
	// Times in WIB, as the team reads them.
	ts := func(c string) string {
		return "coalesce(to_char(" + c + " at time zone 'Asia/Jakarta', 'YYYY-MM-DD HH24:MI:SS'), '')"
	}
	t := func(c string) string { return "coalesce(" + c + "::text, '')" }
	cols := []string{t("s.id"), ts("s.created_at"), t("s.source"), t("s.mode"),
		t("case when s.source = 'bot-v4' then s.config_v4_id else s.config_id end"), t("s.engine"),
		t("coalesce(s.shadow, false)"), t("s.direction"), t("s.timeframe"), t("s.entry_price"), t("s.sl_price"),
		t("s.tp_price"), t("s.tp2_price"), t("s.tp3_price"), t("s.tp4_price"), t("s.status"), t("s.outcome"),
		ts("s.triggered_at"), ts("s.closed_at"), t("s.exit_price"), t("s.r_net"), t("s.r_net_v3"), t("s.pnl_pips"),
		t("s.mfe_pips"), t("s.mae_pips"), t("s.shadow_reason"), t("s.notes")}
	rows, err := a.db.Query(ctx, "select array["+strings.Join(cols, ", ")+"] from signals s where "+f.sql()+
		" order by s.created_at desc, s.id desc", f.args...)
	if err != nil {
		fail(w, err)
		return
	}
	defer rows.Close()
	if err := audit(ctx, a.db, &u.ID, "export", "signals.csv", map[string]any{"filters": r.URL.Query(), "rows": n}); err != nil {
		fail(w, err)
		return
	}
	src := r.URL.Query().Get("source")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="signals-%s-%s.csv"`, src, time.Now().In(wib).Format("20060102")))
	cw := csv.NewWriter(w)
	cw.Write(csvHeader)
	for rows.Next() {
		var rec []string
		if err := rows.Scan(&rec); err != nil {
			return // headers are gone; the truncated file is the only signal left
		}
		cw.Write(rec)
	}
	cw.Flush()
}
