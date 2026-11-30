package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// outcomeConds are the outcome / cancel-reason counts per source, matching signal_stats_v3/v4.
var outcomeConds = map[bool][][2]string{
	false: { // v3
		{"tp2", "s.outcome = 'win'"},
		{"partial", "s.outcome = 'partial'"},
		{"loss", "s.outcome = 'loss'"},
		{"missed_tp1", "s.status = 'cancelled' and s.notes like '%missed%'"},
		{"expired", "s.status = 'cancelled' and s.triggered_at is null and (s.notes is null or s.notes like '%weekend%')"},
	},
	true: { // v4
		{"tp1", "s.outcome = 'tp1'"},
		{"tp2", "s.outcome = 'tp2'"},
		{"tp3", "s.outcome = 'tp3'"},
		{"tp4", "s.outcome = 'tp4'"},
		{"loss", "s.outcome = 'loss'"},
		{"force_closed", "s.outcome in ('breakeven', 'win')"},
		{"missed_tp1", "s.status = 'cancelled' and s.notes like '%missed%'"},
		{"expired", "s.status = 'cancelled' and s.triggered_at is null and (s.notes is null or s.notes like '%weekend%')"},
		{"unresolved", "s.status = 'cancelled' and s.notes like '%unresolved%'"},
		{"invalidated", "s.status = 'cancelled' and s.triggered_at is null and s.notes is not null and s.notes not like '%missed%' and s.notes not like '%weekend%' and s.notes not like '%unresolved%'"},
		{"manual_closed", "s.status = 'closed' and s.notes like '%manual close%'"},
	},
}

const resolved = "s.status in ('closed', 'cancelled')"

// aggs are the raw aggregates over signals s that metricsJSON reads (spec §7.2).
func aggs(v4 bool) string {
	parts := []string{
		"count(*) as n",
		"count(*) filter (where s.triggered_at is not null) as filled",
		"count(*) filter (where s.status in ('pending', 'triggered')) as open",
		"count(*) filter (where " + resolved + ") as resolved",
		"count(*) filter (where s.status = 'closed') as closed",
		"count(*) filter (where s.status = 'closed' and s.r_net > 0) as wins",
		"count(*) filter (where s.status = 'closed' and s.r_net < 0) as losses",
		"count(*) filter (where s.status = 'closed' and s.r_net = 0) as flat",
		"coalesce(sum(s.r_net) filter (where " + resolved + "), 0) as total_r",
		"sum(s.pnl_pips) filter (where s.status = 'closed') as pips",
		"avg(s.mfe_pips) filter (where s.status = 'closed') as mfe",
		"avg(s.mae_pips) filter (where s.status = 'closed') as mae",
	}
	if v4 {
		parts = append(parts, "coalesce(sum(s.r_net_v3), 0) as total_r_v3")
		rev := func(verdict, extra string) string {
			c := "exists (select 1 from web.signal_review r where r.signal_id = s.id" + verdict + ")"
			return "count(*) filter (where " + c + extra + ")"
		}
		won := " and s.status = 'closed' and s.r_net > 0" // the `wins` definition
		parts = append(parts,
			rev("", "")+" as reviewed",
			rev(" and r.verdict = 'valid'", "")+" as valid",
			rev(" and r.verdict = 'invalid'", "")+" as invalid",
			rev(" and r.verdict = 'valid'", won)+" as valid_won",
			rev(" and r.verdict = 'invalid'", won)+" as invalid_won")
	} else {
		parts = append(parts, "null::numeric as total_r_v3",
			"null::int as reviewed", "null::int as valid", "null::int as invalid", "null::int as valid_won", "null::int as invalid_won")
	}
	for _, o := range outcomeConds[v4] {
		parts = append(parts, fmt.Sprintf("count(*) filter (where %s) as o_%s", o[1], o[0]))
	}
	return strings.Join(parts, ", ")
}

// metricsJSON builds the Metrics object over a row a produced by aggs.
func metricsJSON(v4 bool, minSample int) string {
	outs := []string{}
	for _, o := range outcomeConds[v4] {
		outs = append(outs, fmt.Sprintf("'%s', a.o_%s", o[0], o[0]))
	}
	return fmt.Sprintf(`json_build_object('n', a.n, 'filled', a.filled, 'open', a.open, 'resolved', a.resolved,
		'closed', a.closed, 'wins', a.wins, 'losses', a.losses, 'flat', a.flat,
		'win_rate', round(a.wins::numeric / nullif(a.closed, 0), 3), 'total_r', round(a.total_r, 3),
		'expectancy_r', round(a.total_r / nullif(a.resolved, 0), 3), 'total_r_v3rule', round(a.total_r_v3, 3),
		'pips', round(a.pips, 1), 'avg_mfe_pips', round(a.mfe, 1), 'avg_mae_pips', round(a.mae, 1),
		'low_sample', a.n < %d, 'outcomes', json_build_object(%s),
		'review', case when a.reviewed is null then null else json_build_object('reviewed', a.reviewed, 'valid', a.valid,
			'invalid', a.invalid, 'valid_won', a.valid_won, 'invalid_won', a.invalid_won) end)`, minSample, strings.Join(outs, ", "))
}

// summaryParams: only group_by=mode may omit the mode (it compares modes side by side).
func summaryParams(q url.Values) (scope, string, error) {
	groupBy := q.Get("group_by")
	if groupBy == "" {
		groupBy = "day"
	}
	if !oneOf(groupBy, "day", "week", "config", "mode") {
		return scope{}, groupBy, bad("invalid_param", "group_by must be day, week, config or mode")
	}
	s, err := parseScope(q, groupBy != "mode")
	return s, groupBy, err
}

func (a *app) handleSummary(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	s, groupBy, err := summaryParams(q)
	if err != nil {
		fail(w, err)
		return
	}
	var key, start, cfg, order string
	switch groupBy {
	case "day":
		key, start, cfg, order = "to_char("+wibDate+"::date, 'YYYY-MM-DD')", "to_char("+wibDate+"::date, 'YYYY-MM-DD')", "null::int", "a.key desc"
	case "week":
		key, start, cfg, order = `to_char(`+wibDate+`::date, 'IYYY-"W"IW')`, "to_char(date_trunc('week', "+wibDate+")::date, 'YYYY-MM-DD')", "null::int", "a.start desc"
	case "config":
		key, start, cfg, order = s.cfgCol()+"::text", "null::text", s.cfgCol(), "a.cfg desc nulls last"
	case "mode":
		key, start, cfg, order = "s.mode", "null::text", "null::int", "array_position(array['safe','moderate','aggressive'], a.key)"
	}
	f := s.filter()
	m := metricsJSON(s.v4(), a.minSample)
	var rows, totals json.RawMessage
	err = a.db.QueryRow(r.Context(), fmt.Sprintf(`select
		(select coalesce(json_agg(json_build_object('key', a.key, 'start', a.start, 'config_id', a.cfg, 'metrics', %[1]s) order by %[2]s), '[]')
			from (select %[3]s as key, %[4]s as start, %[5]s as cfg, %[6]s from signals s where %[7]s group by 1, 2, 3) a),
		(select %[1]s from (select %[6]s from signals s where %[7]s) a)`,
		m, order, key, start, cfg, aggs(s.v4()), f.sql()), f.args...).Scan(&rows, &totals)
	if err != nil {
		fail(w, err)
		return
	}
	if groupBy == "mode" && s.Mode == nil {
		totals = json.RawMessage("null") // never sum across modes
	}
	writeJSON(w, 200, map[string]any{"scope": s, "min_sample": a.minSample, "group_by": groupBy, "rows": rows, "totals": totals})
}

type equityPoint struct {
	T        time.Time `json:"t"`
	SignalID int64     `json:"signal_id"`
	R        float64   `json:"r"`
	CumR     float64   `json:"cum_r"`
	Drawdown float64   `json:"drawdown"`
}

type equitySummary struct {
	N                   int     `json:"n"`
	TotalR              float64 `json:"total_r"`
	MaxDrawdown         float64 `json:"max_drawdown"`
	LongestLosingStreak int     `json:"longest_losing_streak"`
	LowSample           bool    `json:"low_sample"`
}

func r6(x float64) float64 { return math.Round(x*1e6) / 1e6 }

// equity fills cum_r and drawdown (running peak from a 0 start, minus cum_r) in place.
func equity(pts []equityPoint, minSample int) equitySummary {
	var cum, peak float64
	sum := equitySummary{N: len(pts), LowSample: len(pts) < minSample}
	streak := 0
	for i := range pts {
		cum = r6(cum + pts[i].R)
		peak = math.Max(peak, cum)
		pts[i].CumR, pts[i].Drawdown = cum, r6(peak-cum)
		sum.MaxDrawdown = math.Max(sum.MaxDrawdown, pts[i].Drawdown)
		if pts[i].R < 0 {
			streak++
			sum.LongestLosingStreak = max(sum.LongestLosingStreak, streak)
		} else {
			streak = 0
		}
	}
	sum.TotalR = cum
	return sum
}

func (a *app) handleEquity(w http.ResponseWriter, r *http.Request, _ *user) {
	s, err := parseScope(r.URL.Query(), true)
	if err != nil {
		fail(w, err)
		return
	}
	ctx := r.Context()
	f := s.filter()
	rows, err := a.db.Query(ctx, `select coalesce(s.closed_at, s.created_at), s.id, s.r_net::float8 from signals s
		where `+f.sql()+` and `+resolved+` and s.r_net is not null order by 1, 2`, f.args...)
	if err != nil {
		fail(w, err)
		return
	}
	pts := []equityPoint{}
	for rows.Next() {
		var p equityPoint
		if err := rows.Scan(&p.T, &p.SignalID, &p.R); err != nil {
			fail(w, err)
			return
		}
		pts = append(pts, p)
	}
	if err := rows.Err(); err != nil {
		fail(w, err)
		return
	}
	var markers json.RawMessage
	err = a.db.QueryRow(ctx, `select coalesce(json_agg(json_build_object('config_id', id, 'activated_at', activated_at) order by activated_at), '[]')
		from `+configTable(s.v4())+` where mode = $1 and activated_at is not null`, *s.Mode).Scan(&markers)
	if err != nil {
		fail(w, err)
		return
	}
	summary := equity(pts, a.minSample)
	writeJSON(w, 200, map[string]any{"scope": s, "min_sample": a.minSample, "points": pts, "summary": summary, "markers": markers})
}

func configTable(v4 bool) string {
	if v4 {
		return "bot_config_v4"
	}
	return "bot_config"
}

const wibHour = "extract(hour from " + wibDate + ")::int"

// dims: SQL key expression and the fixed domain (nil = only keys present, sorted).
var dims = map[string]struct {
	expr   string
	domain []string
	v4     bool
}{
	"hour":      {wibHour + "::text", hours(), false},
	"weekday":   {"lower(to_char(" + wibDate + ", 'dy'))", []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}, false},
	"session":   {"case when " + wibHour + " between 5 and 13 then 'asia' when " + wibHour + " between 14 and 18 then 'london' else 'new_york' end", []string{"asia", "london", "new_york"}, false},
	"direction": {"s.direction", []string{"long", "short"}, false},
	"engine":    {"coalesce(s.engine, 'none')", nil, true},
	"zone_kind": {"coalesce((select string_agg(k, '+' order by o) from jsonb_array_elements_text(s.confluence->'items'->0->'kinds') with ordinality t(k, o)), 'none')", nil, true},
}

func hours() []string {
	h := make([]string, 24)
	for i := range h {
		h[i] = strconv.Itoa(i)
	}
	return h
}

type cell struct {
	Key         string   `json:"key"`
	Key2        *string  `json:"key2"`
	N           int      `json:"n"`
	Wins        int      `json:"wins"`
	Losses      int      `json:"losses"`
	WinRate     *float64 `json:"win_rate"`
	TotalR      float64  `json:"total_r"`
	ExpectancyR *float64 `json:"expectancy_r"`
	LowSample   bool     `json:"low_sample"`
	closed      int
	resolved    int
}

func ratio(a float64, b int) *float64 {
	if b == 0 {
		return nil
	}
	v := math.Round(a/float64(b)*1000) / 1000
	return &v
}

// fillCells returns every cell of the dim (× dim2) grid in natural order, zero where empty.
func fillCells(found []cell, d1, d2 string, minSample int) []cell {
	keys := func(dim string, pick func(c cell) string) []string {
		if dom := dims[dim].domain; dom != nil {
			return dom
		}
		seen := map[string]bool{}
		out := []string{}
		for _, c := range found {
			if k := pick(c); !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	k1 := keys(d1, func(c cell) string { return c.Key })
	k2 := []string{""}
	if d2 != "" {
		k2 = keys(d2, func(c cell) string { return *c.Key2 })
	}
	byKey := map[[2]string]cell{}
	for _, c := range found {
		k := [2]string{c.Key, ""}
		if c.Key2 != nil {
			k[1] = *c.Key2
		}
		byKey[k] = c
	}
	out := []cell{}
	for _, a := range k1 {
		for _, b := range k2 {
			c := byKey[[2]string{a, b}]
			c.Key = a
			if d2 != "" {
				c.Key2 = &b
			}
			c.WinRate, c.ExpectancyR = ratio(float64(c.Wins), c.closed), ratio(c.TotalR, c.resolved)
			c.TotalR = math.Round(c.TotalR*1000) / 1000
			c.LowSample = c.N < minSample
			out = append(out, c)
		}
	}
	return out
}

func (a *app) handleBreakdown(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	s, err := parseScope(q, true)
	if err != nil {
		fail(w, err)
		return
	}
	d1, d2 := q.Get("dim"), q.Get("dim2")
	for _, d := range []string{d1, d2} {
		if d == "" {
			continue
		}
		dim, ok := dims[d]
		if !ok {
			fail(w, bad("invalid_param", "dim must be one of hour, weekday, session, direction, engine, zone_kind"))
			return
		}
		if dim.v4 && !s.v4() {
			fail(w, bad("v4_only", d+" is a bot-v4 dimension"))
			return
		}
	}
	if d1 == "" {
		fail(w, bad("invalid_param", "dim is required"))
		return
	}
	if d1 == d2 {
		fail(w, bad("invalid_param", "dim2 must differ from dim"))
		return
	}
	k2 := "null::text"
	if d2 != "" {
		k2 = dims[d2].expr
	}
	f := s.filter()
	rows, err := a.db.Query(r.Context(), fmt.Sprintf(`select %s, %s, count(*),
		count(*) filter (where s.status = 'closed' and s.r_net > 0), count(*) filter (where s.status = 'closed' and s.r_net < 0),
		count(*) filter (where s.status = 'closed'), count(*) filter (where %s),
		coalesce(sum(s.r_net) filter (where %s), 0)::float8
		from signals s where %s group by 1, 2`, dims[d1].expr, k2, resolved, resolved, f.sql()), f.args...)
	if err != nil {
		fail(w, err)
		return
	}
	found := []cell{}
	for rows.Next() {
		var c cell
		if err := rows.Scan(&c.Key, &c.Key2, &c.N, &c.Wins, &c.Losses, &c.closed, &c.resolved, &c.TotalR); err != nil {
			fail(w, err)
			return
		}
		found = append(found, c)
	}
	if err := rows.Err(); err != nil {
		fail(w, err)
		return
	}
	var dim2 *string
	if d2 != "" {
		dim2 = &d2
	}
	writeJSON(w, 200, map[string]any{"scope": s, "min_sample": a.minSample, "dim": d1, "dim2": dim2,
		"cells": fillCells(found, d1, d2, a.minSample)})
}

var monthRe = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

func (a *app) handleCalendar(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	s, err := parseScope(q, true)
	if err != nil {
		fail(w, err)
		return
	}
	month := q.Get("month")
	if !monthRe.MatchString(month) {
		fail(w, bad("invalid_param", "month must be YYYY-MM"))
		return
	}
	f := s.filter()
	f.add("to_char("+wibDate+", 'YYYY-MM') = ?", month)
	var days json.RawMessage
	err = a.db.QueryRow(r.Context(), fmt.Sprintf(`select coalesce(json_agg(json_build_object('date', a.d, 'n', a.n, 'wins', a.wins,
		'losses', a.losses, 'total_r', round(a.total_r, 3), 'low_sample', a.n < %d) order by a.d), '[]')
		from (select to_char(%s::date, 'YYYY-MM-DD') as d, %s from signals s where %s group by 1) a`,
		a.minSample, wibDate, aggs(s.v4()), f.sql()), f.args...).Scan(&days)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"scope": s, "min_sample": a.minSample, "month": month, "days": days})
}
