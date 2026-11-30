package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

const staleAfter = 180 * time.Second

type heartbeat struct {
	At        time.Time       `json:"at"`
	StartedAt time.Time       `json:"started_at"`
	AgeS      int             `json:"age_s"`
	Stale     bool            `json:"stale"`
	Payload   json.RawMessage `json:"payload"`
	full      map[string]json.RawMessage
}

// loadHeartbeat returns nil when bot v4 never wrote one.
func (a *app) loadHeartbeat(ctx context.Context, now time.Time) (*heartbeat, error) {
	h := &heartbeat{}
	var raw []byte
	err := a.db.QueryRow(ctx, "select at, started_at, payload from bot_heartbeat where bot = 'v4'").Scan(&h.At, &h.StartedAt, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &h.full); err != nil {
		return nil, err
	}
	// editable/locked are served by /configs/v4/editable, not /status
	p := map[string]json.RawMessage{}
	for k, v := range h.full {
		if k != "editable" && k != "locked" {
			p[k] = v
		}
	}
	h.Payload, _ = json.Marshal(p)
	h.AgeS = int(now.Sub(h.At).Seconds())
	h.Stale = now.Sub(h.At) > staleAfter
	return h, nil
}

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request, _ *user) {
	ctx := r.Context()
	now := time.Now().UTC()
	hb, err := a.loadHeartbeat(ctx, now)
	if err != nil {
		fail(w, err)
		return
	}
	var settings, v3 json.RawMessage
	err = a.db.QueryRow(ctx, `select
		(select row_to_json(x) from (select paused, forward_mode, muted_modes, updated_at, updated_by from bot_settings where bot = 'v4') x),
		(select json_build_object('safe', max(created_at) filter (where mode = 'safe'),
			'moderate', max(created_at) filter (where mode = 'moderate'),
			'aggressive', max(created_at) filter (where mode = 'aggressive'))
		 from signals where source = 'bot-v3')`).Scan(&settings, &v3)
	if err != nil {
		fail(w, err)
		return
	}
	if settings == nil {
		settings = json.RawMessage("null")
	}
	writeJSON(w, 200, map[string]any{
		"server_time": now,
		"v4":          map[string]any{"heartbeat": hb, "settings": settings},
		"v3":          map[string]any{"last_signal_at": v3},
	})
}

func (a *app) handleEditable(w http.ResponseWriter, r *http.Request, _ *user) {
	hb, err := a.loadHeartbeat(r.Context(), time.Now())
	if err != nil {
		fail(w, err)
		return
	}
	if hb == nil {
		apiError(w, 503, "bot_stale", "bot v4 has never written a heartbeat")
		return
	}
	if hb.Stale {
		apiError(w, 503, "bot_stale", fmt.Sprintf("bot v4 heartbeat is %d s old", hb.AgeS))
		return
	}
	editable, locked := hb.full["editable"], hb.full["locked"]
	if editable == nil {
		editable = json.RawMessage("{}")
	}
	if locked == nil {
		locked = json.RawMessage("[]")
	}
	writeJSON(w, 200, map[string]any{"heartbeat_at": hb.At, "editable": editable, "locked": locked})
}

// feedEvent is the StreamFeedEvent for the SSE stream: the bot's feed from its heartbeat.
func (a *app) feedEvent(ctx context.Context) any {
	hb, err := a.loadHeartbeat(ctx, time.Now())
	if err != nil || hb == nil {
		return map[string]any{"feed": nil, "heartbeat_at": nil, "stale": true}
	}
	feed := hb.full["feed"]
	if feed == nil {
		feed = json.RawMessage("null")
	}
	return map[string]any{"feed": feed, "heartbeat_at": hb.At, "stale": hb.Stale}
}
