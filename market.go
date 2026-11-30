package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// bar is [open time (unix s), open, high, low, close, volume].
type bar [6]float64

var tfSec = map[string]int64{"M1": 60, "M5": 300, "M15": 900, "M30": 1800, "H1": 3600, "H4": 14400, "D1": 86400}

var tfInterval = map[string]string{"M1": "1m", "M5": "5m", "M15": "15m", "M30": "30m", "H1": "1h", "H4": "4h", "D1": "1d"}

const symbol = "XAUUSD"

type sseEvent struct {
	name string
	data any
}

type cachedBars struct {
	closed  []bar // ascending
	forming *bar
	at      time.Time
}

// market owns the one biquote SignalR connection, aggregates ticks into forming bars and fans
// them out to SSE subscribers. Spec §6.5.
type market struct {
	base, recDir string
	client       *http.Client

	mu       sync.Mutex
	cache    map[string]*cachedBars // latest REST bars per tf
	forming  map[string]*bar        // live forming bar per tf (seeded from REST, updated by ticks)
	lastTick time.Time
	state    string // hub's market state: open | closed
	subs     map[chan sseEvent]string
	resyncAt map[string]time.Time // last resync per tf, so subscribers don't each trigger one
}

func newMarket(base, recDir string) *market {
	return &market{
		base: strings.TrimRight(base, "/"), recDir: recDir, client: &http.Client{Timeout: 15 * time.Second},
		cache: map[string]*cachedBars{}, forming: map[string]*bar{}, subs: map[chan sseEvent]string{}, resyncAt: map[string]time.Time{},
	}
}

// ---- REST

// fetch returns closed bars (ascending, open time < to when to > 0) and the forming bar.
func (m *market) fetch(ctx context.Context, tf string, to int64, limit int) ([]bar, *bar, error) {
	u := fmt.Sprintf("%s/api/%s/ohlc?interval=%s&limit=%d", m.base, symbol, tfInterval[tf], limit)
	if to > 0 { // biquote's `to` is an inclusive ISO time
		u += "&to=" + url.QueryEscape(time.Unix(to-1, 0).UTC().Format(time.RFC3339))
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	res, err := m.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, nil, fmt.Errorf("biquote %s HTTP %d", tf, res.StatusCode)
	}
	var body struct {
		Bars []struct {
			OpenTime               time.Time
			Open, High, Low, Close float64
			TickVolume             float64
			IsOpen                 bool
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, nil, err
	}
	var closed []bar
	var forming *bar
	for i := len(body.Bars) - 1; i >= 0; i-- { // newest first upstream
		b := body.Bars[i]
		x := bar{float64(b.OpenTime.Unix()), b.Open, b.High, b.Low, b.Close, b.TickVolume}
		switch {
		case b.IsOpen:
			forming = &x
		case to == 0 || int64(x[0]) < to:
			closed = append(closed, x)
		}
	}
	return closed, forming, nil
}

// latest serves the cached newest bars, refreshing every 15 s or once a new bar has closed
// (newest closed open + 2·tf ≤ now, the bot's rule).
func (m *market) latest(ctx context.Context, tf string) (*cachedBars, error) {
	m.mu.Lock()
	c := m.cache[tf]
	m.mu.Unlock()
	now := time.Now()
	if c != nil && now.Sub(c.at) < 15*time.Second &&
		(len(c.closed) == 0 || int64(c.closed[len(c.closed)-1][0])+2*tfSec[tf] > now.Unix()) {
		return c, nil
	}
	closed, forming, err := m.fetch(ctx, tf, 0, 1000)
	if err != nil {
		if c != nil {
			log.Printf("bars %s: %v (serving cache)", tf, err)
			return c, nil
		}
		return nil, err
	}
	c = &cachedBars{closed, forming, now}
	m.mu.Lock()
	m.cache[tf] = c
	m.mu.Unlock()
	return c, nil
}

// recorded returns up to n closed bars of tf with open time < before from the bot's recordings
// (bot/var/v4/rec/YYYY-MM-DD.jsonl), ascending, deduped by open time.
// ponytail: re-reads the day files on every call; add an index if recording history gets long.
func (m *market) recorded(tf string, before int64, n int) []bar {
	files, _ := filepath.Glob(filepath.Join(m.recDir, "*.jsonl"))
	slices.Sort(files)
	lastDay := time.Unix(before, 0).UTC().Format(time.DateOnly)
	got := map[int64]bar{}
	for i := len(files) - 1; i >= 0 && len(got) < n; i-- {
		if strings.TrimSuffix(filepath.Base(files[i]), ".jsonl") > lastDay {
			continue
		}
		f, err := os.Open(files[i])
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			var line struct {
				Closed map[string][][]float64 `json:"closed"`
			}
			if json.Unmarshal(sc.Bytes(), &line) != nil {
				continue
			}
			for _, b := range line.Closed[tf] {
				if len(b) >= 6 && int64(b[0]) < before {
					got[int64(b[0])] = bar(b[:6])
				}
			}
		}
		f.Close()
	}
	out := make([]bar, 0, len(got))
	for _, b := range got {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b bar) int { return int(a[0] - b[0]) })
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// bars answers GET /market/bars: biquote first, older history from recordings.
func (m *market) bars(ctx context.Context, tf string, to int64, limit int) (closed []bar, forming *bar, source string, err error) {
	if to == 0 {
		var c *cachedBars
		if c, err = m.latest(ctx, tf); err == nil {
			closed, forming = c.closed, c.forming
		}
	} else {
		closed, _, err = m.fetch(ctx, tf, to, limit)
	}
	if err != nil {
		log.Printf("bars %s: %v", tf, err)
	}
	if len(closed) > limit {
		closed = closed[len(closed)-limit:]
	}
	source = "biquote"
	if len(closed) < limit {
		before := to
		if len(closed) > 0 {
			before = int64(closed[0][0])
		} else if before == 0 {
			before = time.Now().Unix()
		}
		if rec := m.recorded(tf, before, limit-len(closed)); len(rec) > 0 {
			closed, source = append(rec, closed...), "recording"
		}
	}
	if len(closed) == 0 && forming == nil && err != nil {
		return nil, nil, "", &errResp{503, "upstream_unavailable", "biquote unreachable and no recorded bars"}
	}
	if closed == nil {
		closed = []bar{}
	}
	return closed, forming, source, nil
}

// ---- live stream

func (m *market) subscribe(tf string) (chan sseEvent, func()) {
	ch := make(chan sseEvent, 64)
	m.mu.Lock()
	m.subs[ch] = tf
	m.mu.Unlock()
	go m.resync(context.Background(), tf, false)
	return ch, func() {
		m.mu.Lock()
		delete(m.subs, ch)
		m.mu.Unlock()
	}
}

// broadcast sends to every subscriber of tf ("" = all). Caller holds m.mu. Slow clients drop events.
func (m *market) broadcast(tf string, ev sseEvent) {
	for ch, t := range m.subs {
		if tf == "" || t == tf {
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func barEvent(name, tf string, b bar) sseEvent {
	return sseEvent{name, map[string]any{"tf": tf, "bar": b}}
}

// onTick folds one mid price into every forming bar; a tick in a new bucket closes the old bar.
func (m *market) onTick(ts time.Time, mid float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastTick = time.Now()
	for tf, sec := range tfSec {
		f := m.forming[tf]
		if f == nil {
			continue // not seeded from REST yet; a resync seeds it
		}
		b := float64(ts.Unix() / sec * sec)
		switch {
		case b > f[0]:
			m.broadcast(tf, barEvent("close", tf, *f))
			m.forming[tf] = &bar{b, mid, mid, mid, mid, 1}
			go func() { // final OHLC from REST once biquote has rolled the bar
				time.Sleep(3 * time.Second)
				m.resync(context.Background(), tf, true)
			}()
		case b == f[0]:
			f[2], f[3], f[4], f[5] = max(f[2], mid), min(f[3], mid), mid, f[5]+1
		default:
			continue
		}
		m.broadcast(tf, barEvent("bar", tf, *m.forming[tf]))
	}
}

// resync replaces tf's forming bar with biquote's (and, after a boundary, re-sends the closed bar).
func (m *market) resync(ctx context.Context, tf string, boundary bool) {
	m.mu.Lock()
	if !boundary && time.Since(m.resyncAt[tf]) < 5*time.Second {
		m.mu.Unlock()
		return
	}
	m.resyncAt[tf] = time.Now()
	m.mu.Unlock()
	closed, forming, err := m.fetch(ctx, tf, 0, 1)
	if err != nil {
		log.Printf("resync %s: %v", tf, err)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if boundary && len(closed) > 0 {
		m.broadcast(tf, barEvent("close", tf, closed[len(closed)-1]))
	}
	if forming != nil && (m.forming[tf] == nil || forming[0] >= m.forming[tf][0]) {
		m.forming[tf] = forming
		m.broadcast(tf, barEvent("bar", tf, *forming))
	}
}

func (m *market) marketEvent() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.state
	if state != "open" {
		state = "closed"
	}
	return map[string]any{"state": state, "stale": state == "open" && time.Since(m.lastTick) > time.Minute}
}

func (m *market) currentForming(tf string) *bar {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f := m.forming[tf]; f != nil {
		c := *f
		return &c
	}
	return nil
}

// run keeps the SignalR connection up (backoff 1 s → 30 s), seeds forming bars, re-syncs
// subscribed tfs every 15 s and broadcasts market-state changes.
func (m *market) run(ctx context.Context) {
	for tf := range tfSec {
		go m.resync(ctx, tf, false)
	}
	go func() {
		t := time.NewTicker(5 * time.Second)
		var last string
		for n := 0; ; n++ {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			ev := m.marketEvent()
			if s := fmt.Sprint(ev); s != last {
				last = s
				m.mu.Lock()
				m.broadcast("", sseEvent{"market", ev})
				m.mu.Unlock()
			}
			if n%3 == 2 { // every 15 s
				m.mu.Lock()
				tfs := map[string]bool{}
				for _, tf := range m.subs {
					tfs[tf] = true
				}
				m.mu.Unlock()
				for tf := range tfs {
					go m.resync(ctx, tf, false)
				}
			}
		}
	}()
	backoff := time.Second
	for ctx.Err() == nil {
		err := m.signalr(ctx, func() { backoff = time.Second })
		log.Printf("signalr lost (%v), retry in %s", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

const rs = "\x1e" // SignalR JSON record separator

// signalr runs one connection to biquote's /hubs/tick until it fails.
// negotiate → wss ?id= → handshake → Subscribe([[symbol]]) → ReceiveTick / ReceiveSubscriptionState.
func (m *market) signalr(ctx context.Context, connected func()) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.base+"/hubs/tick/negotiate?negotiateVersion=1", nil)
	res, err := m.client.Do(req)
	if err != nil {
		return err
	}
	var neg struct{ ConnectionToken string }
	err = json.NewDecoder(res.Body).Decode(&neg)
	res.Body.Close()
	if err != nil || neg.ConnectionToken == "" {
		return fmt.Errorf("negotiate: HTTP %d %v", res.StatusCode, err)
	}
	wsURL := "ws" + strings.TrimPrefix(m.base, "http") + "/hubs/tick?id=" + url.QueryEscape(neg.ConnectionToken)
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send := func(v any) error {
		b, _ := json.Marshal(v)
		return c.Write(ctx, websocket.MessageText, append(b, rs...))
	}
	if err := send(map[string]any{"protocol": "json", "version": 1}); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if send(map[string]int{"type": 6}) != nil {
					cancel()
				}
			}
		}
	}()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return err
		}
		for _, part := range strings.Split(string(data), rs) {
			if part == "" {
				continue
			}
			var msg struct {
				Type      *int
				Target    string
				Arguments json.RawMessage
				Error     string
			}
			if json.Unmarshal([]byte(part), &msg) != nil {
				continue
			}
			switch {
			case msg.Type == nil: // handshake response
				if msg.Error != "" {
					return fmt.Errorf("handshake: %s", msg.Error)
				}
				if err := send(map[string]any{"type": 1, "target": "Subscribe", "arguments": [][]string{{symbol}}}); err != nil {
					return err
				}
				connected()
				log.Print("signalr connected")
			case *msg.Type == 1 && msg.Target == "ReceiveTick":
				var ticks []struct {
					Symbol    string
					Mid       float64
					Timestamp time.Time
				}
				json.Unmarshal(msg.Arguments, &ticks)
				for _, t := range ticks {
					if t.Symbol == symbol && t.Mid > 0 {
						m.onTick(t.Timestamp, t.Mid)
					}
				}
			case *msg.Type == 1 && msg.Target == "ReceiveSubscriptionState":
				var states [][]struct{ Symbol, State string }
				json.Unmarshal(msg.Arguments, &states)
				for _, s := range slices.Concat(states...) {
					if s.Symbol == symbol {
						m.mu.Lock()
						m.state = s.State
						m.mu.Unlock()
					}
				}
			case *msg.Type == 7:
				return fmt.Errorf("server closed: %s", msg.Error)
			}
		}
	}
}

// ---- handlers

func (a *app) handleBars(w http.ResponseWriter, r *http.Request, _ *user) {
	q := r.URL.Query()
	tf := q.Get("tf")
	if _, ok := tfSec[tf]; !ok {
		fail(w, bad("invalid_param", "tf must be one of M1, M5, M15, M30, H1, H4, D1"))
		return
	}
	var to int64
	if s := q.Get("to"); s != "" {
		var err error
		if to, err = strconv.ParseInt(s, 10, 64); err != nil || to <= 0 {
			fail(w, bad("invalid_param", "to must be unix seconds"))
			return
		}
	}
	limit, err := intParam(r, "limit", 500, 1, 1000)
	if err != nil {
		fail(w, err)
		return
	}
	closed, forming, source, err := a.market.bars(r.Context(), tf, to, limit)
	if err != nil {
		fail(w, err)
		return
	}
	if to > 0 {
		forming = nil
	}
	writeJSON(w, 200, map[string]any{"tf": tf, "source": source, "bars": closed, "forming": forming})
}

func (a *app) handleStream(w http.ResponseWriter, r *http.Request, _ *user) {
	tf := r.URL.Query().Get("tf")
	if _, ok := tfSec[tf]; !ok {
		fail(w, bad("invalid_param", "tf must be one of M1, M5, M15, M30, H1, H4, D1"))
		return
	}
	ctx := r.Context()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // nginx: don't buffer the stream
	w.WriteHeader(200)
	send := func(ev sseEvent) error {
		b, _ := json.Marshal(ev.data)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	ch, unsubscribe := a.market.subscribe(tf)
	defer unsubscribe()
	send(sseEvent{"market", a.market.marketEvent()})
	send(sseEvent{"feed", a.feedEvent(ctx)})
	if f := a.market.currentForming(tf); f != nil {
		send(barEvent("bar", tf, *f))
	}
	ping, feed := time.NewTicker(15*time.Second), time.NewTicker(30*time.Second)
	defer ping.Stop()
	defer feed.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			err = send(ev)
		case <-feed.C:
			err = send(sseEvent{"feed", a.feedEvent(ctx)})
		case <-ping.C:
			if _, err = fmt.Fprint(w, ": ping\n\n"); err == nil {
				err = rc.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}
