package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Review is one manual verdict on a v4 signal (web.signal_review, one row per signal).
type Review struct {
	Verdict      string  `json:"verdict"`
	Note         *string `json:"note"`
	ReviewedBy   int64   `json:"reviewed_by"`
	ReviewerName *string `json:"reviewer_name"`
	ReviewedAt   string  `json:"reviewed_at"`
}

var errNoV4Signal = &errResp{404, "not_found", "no such v4 signal"}

// upsertReview writes the verdict and its audit row in tx. Only bot-v4 signals can be reviewed.
func upsertReview(ctx context.Context, tx pgx.Tx, id, uid int64, verdict string, note *string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := tx.QueryRow(ctx, `with s as (select id from signals where id = $1 and source = 'bot-v4'),
		r as (insert into web.signal_review (signal_id, verdict, note, reviewed_by)
			select s.id, $2, $3, $4 from s
			on conflict (signal_id) do update set verdict = excluded.verdict, note = excluded.note,
				reviewed_by = excluded.reviewed_by, reviewed_at = now()
			returning *)
		select json_build_object('verdict', r.verdict, 'note', r.note, 'reviewed_by', r.reviewed_by,
			'reviewer_name', u.display_name, 'reviewed_at', r.reviewed_at)
		from r left join web.users u on u.telegram_id = r.reviewed_by`, id, verdict, note, uid).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoV4Signal
	} else if err != nil {
		return nil, err
	}
	err = audit(ctx, tx, &uid, "review", "signal:"+strconv.FormatInt(id, 10), map[string]any{"verdict": verdict, "note": note})
	return raw, err
}

func reviewID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiError(w, 404, "not_found", "no such signal")
		return 0, false
	}
	return id, true
}

func (a *app) handlePutReview(w http.ResponseWriter, r *http.Request, u *user) {
	id, ok := reviewID(w, r)
	if !ok {
		return
	}
	var req struct {
		Verdict string  `json:"verdict"`
		Note    *string `json:"note"`
	}
	if err := decodeBody(r, &req); err != nil {
		fail(w, err)
		return
	}
	if !oneOf(req.Verdict, "valid", "invalid") {
		apiError(w, 422, "invalid_args", "verdict must be valid or invalid")
		return
	}
	if req.Note != nil && utf8.RuneCountInString(*req.Note) > 500 {
		apiError(w, 422, "invalid_args", "note must be at most 500 characters")
		return
	}
	if req.Note != nil && *req.Note == "" {
		req.Note = nil
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	raw, err := upsertReview(ctx, tx, id, u.ID, req.Verdict, req.Note)
	if err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}

// Idempotent: deleting a missing review is still 204.
func (a *app) handleDeleteReview(w http.ResponseWriter, r *http.Request, u *user) {
	id, ok := reviewID(w, r)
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
	if _, err := tx.Exec(ctx, "delete from web.signal_review where signal_id = $1", id); err != nil {
		fail(w, err)
		return
	}
	if err := audit(ctx, tx, &u.ID, "review", "signal:"+strconv.FormatInt(id, 10), map[string]any{"verdict": nil}); err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(204)
}
