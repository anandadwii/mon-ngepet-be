package main

import (
	"encoding/json"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"
)

type diffEntry struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	Old  any    `json:"old,omitempty"`
	New  any    `json:"new,omitempty"`
}

// flatten maps every leaf of a JSON object to its dotted path. Arrays are leaves.
func flatten(prefix string, v any, out map[string]any) {
	m, ok := v.(map[string]any)
	if !ok || (len(m) == 0 && prefix != "") {
		out[prefix] = v
		return
	}
	for k, x := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		flatten(p, x, out)
	}
}

// diffJSON is a generic dotted-path diff of two JSON objects (no domain logic), sorted by path.
func diffJSON(oldRaw, newRaw []byte) []diffEntry {
	var o, n any
	json.Unmarshal(oldRaw, &o)
	json.Unmarshal(newRaw, &n)
	fo, fn := map[string]any{}, map[string]any{}
	flatten("", o, fo)
	flatten("", n, fn)
	out := []diffEntry{}
	for p, nv := range fn {
		if ov, ok := fo[p]; !ok {
			out = append(out, diffEntry{Path: p, Op: "added", New: nv})
		} else if !reflect.DeepEqual(ov, nv) {
			out = append(out, diffEntry{Path: p, Op: "changed", Old: ov, New: nv})
		}
	}
	for p, ov := range fo {
		if _, ok := fn[p]; !ok {
			out = append(out, diffEntry{Path: p, Op: "removed", Old: ov})
		}
	}
	slices.SortFunc(out, func(a, b diffEntry) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	return out
}

type configPerf struct {
	N           int      `json:"n"`
	Closed      int      `json:"closed"`
	WinRate     *float64 `json:"win_rate"`
	TotalR      float64  `json:"total_r"`
	ExpectancyR *float64 `json:"expectancy_r"`
	LowSample   bool     `json:"low_sample"`
}

type config struct {
	ID          int             `json:"id"`
	Version     string          `json:"version"`
	Mode        string          `json:"mode"`
	Status      string          `json:"status"`
	ParentID    *int            `json:"parent_id"`
	CreatedBy   string          `json:"created_by"`
	Rationale   *string         `json:"rationale"`
	CreatedAt   time.Time       `json:"created_at"`
	ActivatedAt *time.Time      `json:"activated_at"`
	Params      json.RawMessage `json:"params"`
	Diff        []diffEntry     `json:"diff_vs_parent"`
	Perf        configPerf      `json:"perf"`
}

// loadConfigs returns every config of a version, newest first, with diff vs parent and the
// performance line over the config's own issued rows. Config tables are small.
func (a *app) loadConfigs(r *http.Request, version string) ([]*config, error) {
	v4 := version == "v4"
	src, col := "bot-v3", "s.config_id"
	if v4 {
		src, col = "bot-v4", "s.config_v4_id"
	}
	rows, err := a.db.Query(r.Context(), `select c.id, c.mode, c.status, c.parent_id, c.created_by, c.rationale, c.created_at,
		c.activated_at, c.params, p.n, p.closed, p.wins, p.resolved, p.total_r
		from `+configTable(v4)+` c cross join lateral (select count(*) as n, count(*) filter (where s.status = 'closed') as closed,
			count(*) filter (where s.status = 'closed' and s.r_net > 0) as wins, count(*) filter (where `+resolved+`) as resolved,
			coalesce(sum(s.r_net) filter (where `+resolved+`), 0)::float8 as total_r
			from signals s where s.source = $1 and `+col+` = c.id and coalesce(s.shadow, false) = false) p
		order by c.id desc`, src)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*config
	byID := map[int]*config{}
	for rows.Next() {
		c := &config{Version: version}
		var wins, res int
		if err := rows.Scan(&c.ID, &c.Mode, &c.Status, &c.ParentID, &c.CreatedBy, &c.Rationale, &c.CreatedAt,
			&c.ActivatedAt, &c.Params, &c.Perf.N, &c.Perf.Closed, &wins, &res, &c.Perf.TotalR); err != nil {
			return nil, err
		}
		c.Perf.WinRate, c.Perf.ExpectancyR = ratio(float64(wins), c.Perf.Closed), ratio(c.Perf.TotalR, res)
		c.Perf.TotalR = math.Round(c.Perf.TotalR*1000) / 1000
		c.Perf.LowSample = c.Perf.N < a.minSample
		out = append(out, c)
		byID[c.ID] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range out {
		c.Diff = []diffEntry{}
		if c.ParentID != nil && byID[*c.ParentID] != nil {
			c.Diff = diffJSON(byID[*c.ParentID].Params, c.Params)
		}
	}
	return out, nil
}

func versionParam(v string) error {
	if v != "v3" && v != "v4" {
		return bad("invalid_param", "version must be v3 or v4")
	}
	return nil
}

func (a *app) handleConfigs(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	version, mode := q.Get("version"), q.Get("mode")
	if err := versionParam(version); err != nil {
		fail(w, err)
		return
	}
	if mode != "" && !oneOf(mode, modes...) {
		fail(w, bad("invalid_param", "mode must be safe, moderate or aggressive"))
		return
	}
	all, err := a.loadConfigs(r, version)
	if err != nil {
		fail(w, err)
		return
	}
	type group struct {
		Mode     string    `json:"mode"`
		Active   *config   `json:"active"`
		Proposed []*config `json:"proposed"`
		History  []*config `json:"history"`
	}
	groups := []*group{}
	for _, m := range modes {
		if mode != "" && m != mode {
			continue
		}
		g := &group{Mode: m, Proposed: []*config{}, History: []*config{}}
		for _, c := range all {
			if c.Mode != m {
				continue
			}
			switch c.Status {
			case "active":
				if g.Active == nil {
					g.Active = c
				}
			case "proposed":
				g.Proposed = append(g.Proposed, c)
			default:
				g.History = append(g.History, c)
			}
		}
		groups = append(groups, g)
	}
	writeJSON(w, 200, map[string]any{"version": version, "min_sample": a.minSample, "modes": groups})
}

func (a *app) handleConfig(w http.ResponseWriter, r *http.Request, _ *user) {
	version := r.PathValue("version")
	id, err := strconv.Atoi(r.PathValue("id"))
	if versionParam(version) != nil || err != nil {
		apiError(w, 404, "not_found", "no such config")
		return
	}
	all, err := a.loadConfigs(r, version)
	if err != nil {
		fail(w, err)
		return
	}
	for _, c := range all {
		if c.ID == id {
			writeJSON(w, 200, c)
			return
		}
	}
	apiError(w, 404, "not_found", "no such config")
}
