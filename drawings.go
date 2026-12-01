package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// Team-shared chart drawings (web.chart_drawings), one row per Vela drawing. data is opaque here:
// the FE restores it through Vela's untrusted-safe fromJSON.

const (
	maxDrawings     = 500
	maxDrawingBytes = 32 << 10
)

const drawingJSON = `json_build_object('id', d.id, 'data', d.data,
	'created_by', d.created_by, 'created_by_name', cu.display_name, 'created_at', d.created_at,
	'updated_by', d.updated_by, 'updated_by_name', uu.display_name, 'updated_at', d.updated_at)`

const drawingJoins = `left join web.users cu on cu.telegram_id = d.created_by
	left join web.users uu on uu.telegram_id = d.updated_by`

func (a *app) handleListDrawings(w http.ResponseWriter, r *http.Request, _ *user) {
	var raw json.RawMessage
	err := a.db.QueryRow(r.Context(), `select json_build_object('items', coalesce(json_agg(`+drawingJSON+` order by d.created_at, d.id), '[]'))
		from web.chart_drawings d `+drawingJoins).Scan(&raw)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}

func drawingID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if id == "" || len(id) > 64 {
		apiError(w, 422, "invalid_args", "id must be 1-64 characters")
		return "", false
	}
	return id, true
}

func (a *app) handlePutDrawing(w http.ResponseWriter, r *http.Request, u *user) {
	id, ok := drawingID(w, r)
	if !ok {
		return
	}
	var req struct {
		Data json.RawMessage `json:"data"`
	}
	if err := decodeBody(r, &req); err != nil {
		fail(w, err)
		return
	}
	data := bytes.TrimSpace(req.Data)
	if len(data) == 0 || data[0] != '{' {
		apiError(w, 422, "invalid_args", "data must be an object")
		return
	}
	if len(data) > maxDrawingBytes {
		apiError(w, 422, "invalid_args", "data must be at most 32 KB")
		return
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	// ponytail: the cap check races two concurrent inserts past 500 by one; harmless for a team of a few.
	var exists bool
	var n int
	if err := tx.QueryRow(ctx, `select exists(select 1 from web.chart_drawings where id = $1), (select count(*) from web.chart_drawings)`, id).Scan(&exists, &n); err != nil {
		fail(w, err)
		return
	}
	if !exists && n >= maxDrawings {
		apiError(w, 422, "invalid_args", "at most 500 drawings")
		return
	}
	var inserted bool
	if err := tx.QueryRow(ctx, `insert into web.chart_drawings (id, data, created_by, updated_by) values ($1, $2, $3, $3)
		on conflict (id) do update set data = excluded.data, updated_by = excluded.updated_by, updated_at = now()
		returning xmax = 0`, id, data, u.ID).Scan(&inserted); err != nil {
		fail(w, err)
		return
	}
	if inserted {
		if err := audit(ctx, tx, &u.ID, "drawing", "drawing:"+id, map[string]any{"op": "create", "type": drawingType(data)}); err != nil {
			fail(w, err)
			return
		}
	}
	var raw json.RawMessage
	if err := tx.QueryRow(ctx, `select `+drawingJSON+` from web.chart_drawings d `+drawingJoins+` where d.id = $1`, id).Scan(&raw); err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}

// Idempotent: deleting a missing drawing is still 204, and audited only when a row went.
func (a *app) handleDeleteDrawing(w http.ResponseWriter, r *http.Request, u *user) {
	id, ok := drawingID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var typ *string
	err = tx.QueryRow(ctx, `delete from web.chart_drawings where id = $1 returning data->>'type'`, id).Scan(&typ)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		fail(w, err)
		return
	}
	if err == nil {
		if err := audit(ctx, tx, &u.ID, "drawing", "drawing:"+id, map[string]any{"op": "delete", "type": typ}); err != nil {
			fail(w, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(204)
}

func drawingType(data []byte) string {
	var d struct {
		Type string `json:"type"`
	}
	json.Unmarshal(data, &d)
	return d.Type
}
