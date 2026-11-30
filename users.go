package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const userCols = "telegram_id, display_name, username, role, active, created_at, created_by"

// idPage serves an id-desc cursor page. sqlFmt has a %s for the condition and a %d for the limit
// placeholder, and selects (id, time, json).
func (a *app) idPage(w http.ResponseWriter, r *http.Request, sqlFmt string) {
	limit, err := intParam(r, "limit", 50, 1, 200)
	if err != nil {
		fail(w, err)
		return
	}
	c, err := decodeCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		fail(w, err)
		return
	}
	f := &where{}
	f.add("true")
	if c != nil {
		f.add("id < ?", c.I)
	}
	f.args = append(f.args, limit+1)
	rows, err := a.db.Query(r.Context(), fmt.Sprintf(sqlFmt, f.sql(), len(f.args)), f.args...)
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

func (a *app) handleAudit(w http.ResponseWriter, r *http.Request, _ *user) {
	a.idPage(w, r, `select x.id, x.at, row_to_json(x) from (select l.id, l.at, l.telegram_id, u.display_name, l.action, l.target, l.payload
		from web.audit_log l left join web.users u using (telegram_id) where %s order by l.id desc limit $%d) x`)
}

func (a *app) handleUsers(w http.ResponseWriter, r *http.Request, _ *user) {
	var items json.RawMessage
	err := a.db.QueryRow(r.Context(), `select coalesce(json_agg(row_to_json(x) order by x.active desc, x.created_at), '[]')
		from (select `+userCols+` from web.users) x`).Scan(&items)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func validName(s string) bool { n := utf8.RuneCountInString(s); return n >= 1 && n <= 100 }

func (a *app) handleCreateUser(w http.ResponseWriter, r *http.Request, u *user) {
	var req struct {
		TelegramID  int64   `json:"telegram_id"`
		DisplayName string  `json:"display_name"`
		Username    *string `json:"username"`
		Role        string  `json:"role"`
	}
	if err := decodeBody(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.TelegramID <= 0 || !validName(req.DisplayName) {
		apiError(w, 422, "invalid_args", "telegram_id and display_name (1–100 chars) are required")
		return
	}
	if _, ok := roleRank[req.Role]; !ok {
		apiError(w, 422, "invalid_args", "role must be viewer, operator or owner")
		return
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var raw json.RawMessage
	err = tx.QueryRow(ctx, `with x as (insert into web.users (telegram_id, display_name, username, role, created_by)
		values ($1, $2, $3, $4, $5) returning `+userCols+`) select row_to_json(x) from x`,
		req.TelegramID, req.DisplayName, req.Username, req.Role, u.ID).Scan(&raw)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		apiError(w, 409, "user_exists", "this Telegram id is already on the team")
		return
	} else if err != nil {
		fail(w, err)
		return
	}
	if err := audit(ctx, tx, &u.ID, "user_add", "user:"+strconv.FormatInt(req.TelegramID, 10), req); err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 201, raw)
}

func (a *app) handleUpdateUser(w http.ResponseWriter, r *http.Request, u *user) {
	id, err := strconv.ParseInt(r.PathValue("telegram_id"), 10, 64)
	if err != nil {
		apiError(w, 404, "not_found", "no such user")
		return
	}
	var req struct {
		DisplayName *string `json:"display_name,omitempty"`
		Role        *string `json:"role,omitempty"`
		Active      *bool   `json:"active,omitempty"`
	}
	if err := decodeBody(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.DisplayName == nil && req.Role == nil && req.Active == nil {
		apiError(w, 422, "invalid_args", "nothing to update")
		return
	}
	if req.DisplayName != nil && !validName(*req.DisplayName) {
		apiError(w, 422, "invalid_args", "display_name must be 1–100 chars")
		return
	}
	if _, ok := roleRank[deref(req.Role, "viewer")]; !ok {
		apiError(w, 422, "invalid_args", "role must be viewer, operator or owner")
		return
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	// Lock the active owners so two concurrent demotions can't both pass the last-owner check.
	var owners []int64
	rows, err := tx.Query(ctx, "select telegram_id from web.users where role = 'owner' and active for update")
	if err == nil {
		owners, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	}
	if err != nil {
		fail(w, err)
		return
	}
	var role string
	var active bool
	if err := tx.QueryRow(ctx, "select role, active from web.users where telegram_id = $1 for update", id).Scan(&role, &active); err != nil {
		fail(w, err)
		return
	}
	losesOwner := role == "owner" && active && (deref(req.Role, "owner") != "owner" || !derefB(req.Active, true))
	if losesOwner && len(owners) <= 1 {
		apiError(w, 409, "last_owner", "the last active owner cannot be demoted or deactivated")
		return
	}
	var raw json.RawMessage
	err = tx.QueryRow(ctx, `with x as (update web.users set display_name = coalesce($2, display_name), role = coalesce($3, role),
		active = coalesce($4, active) where telegram_id = $1 returning `+userCols+`) select row_to_json(x) from x`,
		id, req.DisplayName, req.Role, req.Active).Scan(&raw)
	if err != nil {
		fail(w, err)
		return
	}
	if req.Active != nil && !*req.Active {
		if _, err := tx.Exec(ctx, "update web.sessions set revoked_at = now() where telegram_id = $1 and revoked_at is null", id); err != nil {
			fail(w, err)
			return
		}
	}
	if err := audit(ctx, tx, &u.ID, "user_update", "user:"+strconv.FormatInt(id, 10), req); err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}

func deref(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

func derefB(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
