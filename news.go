package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Releases card: high-impact US events from biquote's calendar plus the release briefs the
// skills write into web.news_brief (migration 2026-12-05-news-brief.sql).

type calEvent struct {
	ID        string   `json:"id"`
	Time      string   `json:"time"`
	Name      string   `json:"name"`
	Unit      *string  `json:"unit"`
	Actual    *float64 `json:"actual"`
	Consensus *float64 `json:"consensus"`
	Previous  *float64 `json:"previous"`
}

// news caches one window of biquote calendar events for 60 s.
type news struct {
	base   string
	client *http.Client

	mu     sync.Mutex
	from   time.Time
	at     time.Time
	events []calEvent
}

func newNews(base string) *news {
	return &news{base: base, client: &http.Client{Timeout: 10 * time.Second}}
}

// calendarWindow is today 00:00 WIB through +7 days.
func calendarWindow(now time.Time) (time.Time, time.Time) {
	y, m, d := now.In(wib).Date()
	from := time.Date(y, m, d, 0, 0, 0, 0, wib).UTC()
	return from, from.AddDate(0, 0, 7)
}

// window returns the window's events; on a biquote error it serves the same window's cache.
func (n *news) window(ctx context.Context, from, to time.Time) ([]calEvent, error) {
	n.mu.Lock()
	sameWindow := n.from.Equal(from)
	cached, fresh := n.events, sameWindow && time.Since(n.at) < time.Minute
	n.mu.Unlock()
	if fresh {
		return cached, nil
	}
	ev, err := n.fetch(ctx, from, to)
	if err != nil {
		if sameWindow {
			log.Printf("calendar: %v (serving cache)", err)
			return cached, nil
		}
		return nil, err
	}
	n.mu.Lock()
	n.from, n.at, n.events = from, time.Now(), ev
	n.mu.Unlock()
	return ev, nil
}

func (n *news) fetch(ctx context.Context, from, to time.Time) ([]calEvent, error) {
	q := url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)},
		"countries": {"US"}, "importance": {"high"}, "limit": {"300"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, n.base+"/api/Calendar?"+q.Encode(), nil)
	res, err := n.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("biquote calendar HTTP %d", res.StatusCode)
	}
	var rows []struct {
		ID, Name                   string
		Time                       time.Time
		Unit                       *string
		Actual, Forecast, Previous *float64
	}
	if err := json.NewDecoder(res.Body).Decode(&rows); err != nil {
		return nil, err
	}
	out := make([]calEvent, 0, len(rows))
	for _, e := range rows {
		out = append(out, calEvent{e.ID, e.Time.UTC().Format(time.RFC3339), e.Name, e.Unit, e.Actual, e.Forecast, e.Previous})
	}
	return out, nil
}

func (a *app) handleNewsCalendar(w http.ResponseWriter, r *http.Request, _ *user) {
	from, to := calendarWindow(time.Now())
	events, err := a.news.window(r.Context(), from, to)
	var calErr *string
	if err != nil {
		log.Printf("calendar: %v", err)
		s := "biquote calendar unreachable"
		calErr, events = &s, []calEvent{}
	}
	var briefs json.RawMessage
	if err := a.db.QueryRow(r.Context(), `select coalesce(json_agg(json_build_object('id', id, 'kind', kind,
		'release_at', release_at, 'verdict', verdict, 'path', path, 'confidence', confidence,
		'tradeability', tradeability, 'grade', grade)
		order by release_at, kind), '[]') from web.news_brief where release_at >= $1 and release_at < $2`, from, to).Scan(&briefs); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"from": from, "to": to, "events": events, "briefs": briefs, "calendar_error": calErr})
}

func (a *app) handleNewsBrief(w http.ResponseWriter, r *http.Request, _ *user) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		apiError(w, 404, "not_found", "no such brief")
		return
	}
	var raw json.RawMessage
	if err := a.db.QueryRow(r.Context(), `select row_to_json(b) from web.news_brief b where id = $1`, id).Scan(&raw); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, raw)
}
