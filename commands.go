package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// commandRoles is the minimum role per command type (spec §6.4).
var commandRoles = map[string]int{
	"pause": roleOperator, "resume": roleOperator, "cancel": roleOperator, "propose": roleOperator,
	"set_forward_mode": roleOwner, "set_muted": roleOwner, "activate": roleOwner, "reject": roleOwner,
}

// validateArgs is shape-only validation (types, required fields, no extras). Domain validation
// (bounds, locked keys, liveness) is the bot's job and comes back as status=failed.
func validateArgs(typ string, args map[string]json.RawMessage) error {
	invalid := func(msg string) error { return &errResp{422, "invalid_args", typ + ": " + msg} }
	want := map[string][]string{
		"pause": {}, "resume": {}, "cancel": {"signal_id"}, "set_forward_mode": {"mode"}, "set_muted": {"mode", "muted"},
		"propose": {"mode", "path", "value", "rationale"}, "activate": {"config_id"}, "reject": {"config_id"},
	}[typ]
	if len(args) != len(want) {
		return invalid("args must have exactly the fields " + strconv.Quote(strings.Join(want, ", ")))
	}
	for _, k := range want {
		if _, ok := args[k]; !ok {
			return invalid("missing " + k)
		}
	}
	isInt := func(k string) bool {
		var n int64
		return json.Unmarshal(args[k], &n) == nil && n > 0
	}
	str := func(k string) (string, bool) {
		var s string
		return s, json.Unmarshal(args[k], &s) == nil
	}
	switch typ {
	case "cancel":
		if !isInt("signal_id") {
			return invalid("signal_id must be a positive integer")
		}
	case "activate", "reject":
		if !isInt("config_id") {
			return invalid("config_id must be a positive integer")
		}
	case "set_forward_mode", "propose", "set_muted":
		if m, ok := str("mode"); !ok || !oneOf(m, modes...) {
			return invalid("mode must be safe, moderate or aggressive")
		}
	}
	if typ == "set_muted" {
		var b bool
		if json.Unmarshal(args["muted"], &b) != nil {
			return invalid("muted must be true or false")
		}
	}
	if typ == "propose" {
		if p, ok := str("path"); !ok || p == "" {
			return invalid("path must be a non-empty string")
		}
		if string(args["value"]) == "null" {
			return invalid("value is required")
		}
		if s, ok := str("rationale"); !ok || utf8.RuneCountInString(s) < 1 || utf8.RuneCountInString(s) > 500 {
			return invalid("rationale must be 1–500 characters")
		}
	}
	return nil
}

const commandCols = "id, bot, type, args, requested_by, requested_by_name, status, result, created_at, finished_at"

func (a *app) handleCreateCommand(w http.ResponseWriter, r *http.Request, u *user) {
	var req struct {
		Type string                     `json:"type"`
		Args map[string]json.RawMessage `json:"args"`
	}
	if err := decodeBody(r, &req); err != nil {
		fail(w, err)
		return
	}
	min, ok := commandRoles[req.Type]
	if !ok {
		apiError(w, 422, "invalid_args", "unknown command type")
		return
	}
	if req.Args == nil {
		apiError(w, 422, "invalid_args", "args is required")
		return
	}
	if roleRank[u.Role] < min {
		apiError(w, 403, "forbidden", "requires role "+roleName(min))
		return
	}
	if err := validateArgs(req.Type, req.Args); err != nil {
		fail(w, err)
		return
	}
	ctx := r.Context()
	tx, err := a.db.Begin(ctx)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	args, _ := json.Marshal(req.Args)
	var id int64
	var raw json.RawMessage
	err = tx.QueryRow(ctx, `with c as (insert into bot_command (bot, type, args, requested_by, requested_by_name)
		values ('v4', $1, $2, $3, $4) returning `+commandCols+`) select c.id, row_to_json(c) from c`,
		req.Type, args, u.ID, u.Name).Scan(&id, &raw)
	if err != nil {
		fail(w, err)
		return
	}
	if err := audit(ctx, tx, &u.ID, "command", "bot_command:"+strconv.FormatInt(id, 10),
		map[string]any{"type": req.Type, "args": json.RawMessage(args)}); err != nil {
		fail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 202, map[string]any{"command": raw})
}

func (a *app) handleCommands(w http.ResponseWriter, r *http.Request, _ *user) {
	a.idPage(w, r, "select x.id, x.created_at, row_to_json(x) from (select "+commandCols+" from bot_command where %s order by id desc limit $%d) x")
}

func (a *app) handleCommand(w http.ResponseWriter, r *http.Request, _ *user) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		apiError(w, 404, "not_found", "no such command")
		return
	}
	var raw json.RawMessage
	if err := a.db.QueryRow(r.Context(), "select row_to_json(x) from (select "+commandCols+" from bot_command where id = $1) x", id).Scan(&raw); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}
