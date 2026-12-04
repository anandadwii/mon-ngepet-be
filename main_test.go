package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func sign(token string, f map[string]string) string {
	keys := []string{}
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := []string{}
	for _, k := range keys {
		lines = append(lines, k+"="+f[k])
	}
	s := sha256.Sum256([]byte(token))
	m := hmac.New(sha256.New, s[:])
	m.Write([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(m.Sum(nil))
}

func TestVerifyTelegram(t *testing.T) {
	tok := "123:abc"
	f := map[string]string{"id": "42", "first_name": "Ana", "username": "ana", "auth_date": "1795740000"}
	h := sign(tok, f)
	body := fmt.Sprintf(`{"id":42,"first_name":"Ana","username":"ana","auth_date":1795740000,"hash":%q}`, h)
	id, ad, _, err := verifyTelegram([]byte(body), tok)
	if err != nil || id != 42 || ad != 1795740000 {
		t.Fatalf("valid: %v %d %d", err, id, ad)
	}
	for name, b := range map[string]string{
		"tampered":    strings.Replace(body, `"Ana"`, `"Bob"`, 1),
		"extra field": strings.Replace(body, `{`, `{"photo_url":"x",`, 1),
		"wrong token": body,
	} {
		k := tok
		if name == "wrong token" {
			k = "999:zzz"
		}
		if _, _, _, err := verifyTelegram([]byte(b), k); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScopeGuards(t *testing.T) {
	cases := map[string]string{
		"":                                    "missing_scope",
		"source=bot-v2":                       "invalid_param",
		"source=bot-v4":                       "missing_scope", // perf needs mode
		"source=bot-v3&mode=safe&engine=smc":  "v4_only",
		"source=bot-v3&mode=safe&shadow=true": "v4_only",
		"source=bot-v4&mode=safe&from=27-11-2026": "invalid_param",
	}
	for q, code := range cases {
		v, _ := url.ParseQuery(q)
		_, err := parseScope(v, true)
		if e, ok := err.(*errResp); !ok || e.code != code {
			t.Errorf("%q: got %v, want %s", q, err, code)
		}
	}
	v, _ := url.ParseQuery("source=bot-v4&mode=safe&engine=fib&shadow=true&config_id=5&from=2026-11-01&to=2026-11-30")
	s, err := parseScope(v, true)
	if err != nil || !s.Shadow || *s.Engine != "fib" || s.cfgCol() != "s.config_v4_id" {
		t.Fatalf("%+v %v", s, err)
	}
	if w := s.filter(); len(w.args) != 7 || !strings.Contains(w.sql(), "$7") {
		t.Fatalf("filter: %s %v", w.sql(), w.args)
	}
}

func TestSignalFilterReviewBias(t *testing.T) {
	for q, code := range map[string]string{
		"source=bot-v3&review=valid": "v4_only",
		"source=bot-v3&d1_bias=with": "v4_only",
		"source=bot-v4&d1_bias=up":   "invalid_param",
		"source=bot-v4&review=maybe": "invalid_param",
	} {
		v, _ := url.ParseQuery(q)
		_, _, err := signalFilter(v)
		if e, ok := err.(*errResp); !ok || e.code != code {
			t.Errorf("%q: got %v, want %s", q, err, code)
		}
	}
	v, _ := url.ParseQuery("source=bot-v4&d1_bias=with&review=none")
	w, _, err := signalFilter(v)
	if err != nil || !strings.Contains(w.sql(), "bias->>'D1'") || !strings.Contains(w.sql(), "not exists") {
		t.Fatalf("%v %v", w, err)
	}
	v, _ = url.ParseQuery("source=bot-v4&review=invalid")
	w, _, _ = signalFilter(v)
	if !strings.Contains(w.sql(), "r.verdict = $") || w.args[len(w.args)-1] != "invalid" {
		t.Fatalf("review=invalid: %s %v", w.sql(), w.args)
	}
}

func TestSummaryParams(t *testing.T) {
	for q, want := range map[string]string{
		"source=bot-v4&group_by=mode": "",
		"source=bot-v4&group_by=day":  "missing_scope",
		"source=bot-v4":               "missing_scope",
		"source=bot-v4&group_by=hour": "invalid_param",
	} {
		v, _ := url.ParseQuery(q)
		_, _, err := summaryParams(v)
		code := ""
		if e, ok := err.(*errResp); ok {
			code = e.code
		} else if err != nil {
			code = err.Error()
		}
		if code != want {
			t.Errorf("%q: got %q, want %q", q, code, want)
		}
	}
	v, _ := url.ParseQuery("source=bot-v4&mode=safe")
	if s, g, err := summaryParams(v); err != nil || g != "day" || *s.Mode != "safe" {
		t.Errorf("default: %v %s %v", s, g, err)
	}
}

func TestDiffJSON(t *testing.T) {
	d := diffJSON([]byte(`{"a":{"b":1,"c":[1,2]},"x":true,"gone":1}`), []byte(`{"a":{"b":2,"c":[1,2]},"x":true,"new":{"k":"v"}}`))
	got, _ := json.Marshal(d)
	want := `[{"path":"a.b","op":"changed","old":1,"new":2},{"path":"gone","op":"removed","old":1},{"path":"new.k","op":"added","new":"v"}]`
	if string(got) != want {
		t.Fatalf("got %s", got)
	}
}

func TestEquity(t *testing.T) {
	pts := []equityPoint{{R: 1.21}, {R: -1.09}, {R: -0.5}, {R: 2}}
	s := equity(pts, 10)
	if pts[1].Drawdown != 1.09 || pts[2].Drawdown != 1.59 || pts[3].Drawdown != 0 || s.MaxDrawdown != 1.59 ||
		s.LongestLosingStreak != 2 || math.Abs(s.TotalR-1.62) > 1e-9 || !s.LowSample {
		t.Fatalf("%+v %+v", pts, s)
	}
	neg := []equityPoint{{R: -1}}
	equity(neg, 10)
	if neg[0].Drawdown != 1 { // peak starts at 0
		t.Fatalf("first loss drawdown %v", neg[0].Drawdown)
	}
}

func TestFillCells(t *testing.T) {
	cells := fillCells([]cell{{Key: "london", N: 12, Wins: 3, closed: 4, resolved: 6, TotalR: 1.5}}, "session", "", 10)
	if len(cells) != 3 || cells[0].Key != "asia" || cells[0].N != 0 || !cells[0].LowSample || cells[0].WinRate != nil {
		t.Fatalf("%+v", cells)
	}
	if l := cells[1]; *l.WinRate != 0.75 || *l.ExpectancyR != 0.25 || l.LowSample {
		t.Fatalf("london %+v", l)
	}
	k := "smc"
	two := fillCells([]cell{{Key: "mon", Key2: &k, N: 1}}, "weekday", "engine", 10)
	if len(two) != 7 || *two[0].Key2 != "smc" || two[0].N != 1 {
		t.Fatalf("2d %+v", two)
	}
}

func TestValidateArgs(t *testing.T) {
	ok := map[string]string{
		"pause":            `{}`,
		"cancel":           `{"signal_id":1042}`,
		"set_forward_mode": `{"mode":"safe"}`,
		"propose":          `{"mode":"moderate","path":"engines.fib.entryRatio","value":0.7,"rationale":"x"}`,
		"activate":         `{"config_id":7}`,
	}
	badArgs := map[string]string{
		"pause":            `{"x":1}`,
		"cancel":           `{"signal_id":"1"}`,
		"set_forward_mode": `{"mode":"yolo"}`,
		"propose":          `{"mode":"moderate","path":"","value":1,"rationale":"x"}`,
		"reject":           `{}`,
	}
	parse := func(s string) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		json.Unmarshal([]byte(s), &m)
		return m
	}
	for typ, a := range ok {
		if err := validateArgs(typ, parse(a)); err != nil {
			t.Errorf("%s %s: %v", typ, a, err)
		}
	}
	for typ, a := range badArgs {
		if err := validateArgs(typ, parse(a)); err == nil {
			t.Errorf("%s %s: accepted", typ, a)
		}
	}
	if err := validateArgs("set_muted", parse(`{"mode":"safe","muted":true}`)); err != nil {
		t.Errorf("set_muted ok: %v", err)
	}
	for _, a := range []string{`{"mode":"safe"}`, `{"mode":"x","muted":true}`, `{"mode":"safe","muted":"yes"}`} {
		if err := validateArgs("set_muted", parse(a)); err == nil {
			t.Errorf("set_muted %s: accepted", a)
		}
	}
}

func TestDBURI(t *testing.T) {
	if got := dbURI("postgres://u:p@ss@h:5432/db"); got != "postgres://u:p%40ss@h:5432/db" {
		t.Fatal(got)
	}
	if got := dbURI("postgres://u:p%40ss@h/db"); got != "postgres://u:p%40ss@h/db" {
		t.Fatal(got)
	}
}

func TestRateLimiter(t *testing.T) {
	l := newRateLimiter(10)
	now := time.Now()
	for i := 0; i < 10; i++ {
		if !l.allow("ip", now) {
			t.Fatal("blocked early")
		}
	}
	if l.allow("ip", now) || !l.allow("other", now) || !l.allow("ip", now.Add(time.Minute)) {
		t.Fatal("window")
	}
}

func TestBarsMergeRecording(t *testing.T) {
	dir := t.TempDir()
	// two recorded M15 bars before the oldest biquote bar, one duplicate across lines
	os.WriteFile(filepath.Join(dir, "2025-11-10.jsonl"), []byte(
		`{"at":"2025-11-10T10:00:00Z","closed":{"M15":[[1762768800,1,2,0,1,5]]}}`+"\n"+
			`{"at":"2025-11-10T10:15:00Z","closed":{"M15":[[1762768800,1,2,0,1,5],[1762769700,1,3,0,2,6]],"M1":[[1762769940,1,1,1,1,1]]}}`+"\n"), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"bars":[{"openTime":"2025-11-10T10:30:00Z","open":2,"high":3,"low":1,"close":2,"tickVolume":9,"isOpen":false}]}`)
	}))
	defer srv.Close()
	m := newMarket(srv.URL, dir)
	// biquote returns 1762770600 (10:30Z) only; recordings fill the 2 older bars
	closed, _, src, err := m.bars(context.Background(), "M15", 1762771500, 5)
	if err != nil || src != "recording" || len(closed) != 3 || closed[0][0] != 1762768800 || closed[2][0] != 1762770600 {
		t.Fatalf("%v %s %v", closed, src, err)
	}
}

func TestOnTickClosesBar(t *testing.T) {
	m := newMarket("http://127.0.0.1:1", t.TempDir())
	m.forming["M1"] = &bar{1795740000, 10, 10, 10, 10, 1}
	ch, stop := make(chan sseEvent, 8), func() {}
	m.subs[ch] = "M1"
	defer stop()
	m.onTick(time.Unix(1795740030, 0), 12)
	m.onTick(time.Unix(1795740060, 0), 11)
	if f := m.forming["M1"]; f[0] != 1795740060 || f[1] != 11 {
		t.Fatalf("forming %v", f)
	}
	var names []string
	for len(ch) > 0 {
		ev := <-ch
		names = append(names, ev.name)
		if ev.name == "close" && ev.data.(map[string]any)["bar"].(bar)[2] != 12 {
			t.Fatalf("close high %v", ev.data)
		}
	}
	if strings.Join(names, ",") != "bar,close,bar" {
		t.Fatalf("events %v", names)
	}
}

// TestMetricsMatchView checks the summary SQL against signal_stats_v4 on the real journal.
// Read-only; skipped without GOLD_JOURNAL_URI.
func TestMetricsMatchView(t *testing.T) {
	uri := os.Getenv("GOLD_JOURNAL_URI")
	if uri == "" {
		t.Skip("GOLD_JOURNAL_URI not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dbURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(ctx, `select mode, sum(issued)::int, sum(resolved)::int, coalesce(sum(total_r_net), 0)::float8, sum(losses)::int
		from signal_stats_v4 where not shadow group by mode`)
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		n, resolved, losses int
		total               float64
	}
	views := map[string]want{}
	for rows.Next() {
		var m string
		var w want
		rows.Scan(&m, &w.n, &w.resolved, &w.total, &w.losses)
		views[m] = w
	}
	if len(views) == 0 {
		t.Skip("no v4 rows")
	}
	for mode, w := range views {
		s := scope{Source: "bot-v4", Mode: &mode}
		f := s.filter()
		var raw []byte
		if err := db.QueryRow(ctx, "select "+metricsJSON(true, 10)+" from (select "+aggs(true)+" from signals s where "+f.sql()+") a", f.args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got struct {
			N, Resolved int
			TotalR      float64  `json:"total_r"`
			Expectancy  *float64 `json:"expectancy_r"`
			Outcomes    map[string]int
		}
		json.Unmarshal(raw, &got)
		if got.N != w.n || got.Resolved != w.resolved || math.Abs(got.TotalR-w.total) > 0.001 || got.Outcomes["loss"] != w.losses {
			t.Errorf("%s: got %s, view %+v", mode, raw, w)
		}
		if w.resolved > 0 && math.Abs(*got.Expectancy-w.total/float64(w.resolved)) > 0.001 {
			t.Errorf("%s expectancy %v", mode, *got.Expectancy)
		}
		var reviewed int
		db.QueryRow(ctx, `select count(*) from web.signal_review r join signals s on s.id = r.signal_id
			where s.source = 'bot-v4' and s.mode = $1 and not coalesce(s.shadow, false)`, mode).Scan(&reviewed)
		var rv struct {
			Review *struct{ Reviewed int }
		}
		json.Unmarshal(raw, &rv)
		if rv.Review == nil || rv.Review.Reviewed != reviewed {
			t.Errorf("%s review: got %s, want reviewed=%d", mode, raw, reviewed)
		}
	}
}

// journalDB opens the journal for DB-backed tests, or skips.
func journalDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	uri := os.Getenv("GOLD_JOURNAL_URI")
	if uri == "" {
		t.Skip("GOLD_JOURNAL_URI not set")
	}
	db, err := pgxpool.New(context.Background(), dbURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestSignalColsShape(t *testing.T) {
	db := journalDB(t)
	var raw []byte
	err := db.QueryRow(context.Background(), "select row_to_json(x) from (select "+signalCols+" from signals s where s.source = 'bot-v4' order by s.id desc limit 1) x").Scan(&raw)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	json.Unmarshal(raw, &m)
	for _, k := range []string{"bias", "review"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %s in %s", k, raw)
		}
	}
}

func TestReviewUpsert(t *testing.T) {
	db := journalDB(t)
	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) // never leaves a row behind
	var v4, v3, uid int64
	if err := tx.QueryRow(ctx, "select id from signals where source = 'bot-v4' order by id desc limit 1").Scan(&v4); err != nil {
		t.Skip("no v4 signal")
	}
	if err := tx.QueryRow(ctx, "select telegram_id from web.users where role = 'owner' limit 1").Scan(&uid); err != nil {
		t.Skip("no owner user")
	}
	if _, err := upsertReview(ctx, tx, v4, uid, "valid", nil); err != nil {
		t.Fatal(err)
	}
	note := "fake breakout"
	raw, err := upsertReview(ctx, tx, v4, uid, "invalid", &note)
	if err != nil {
		t.Fatal(err)
	}
	var got Review
	json.Unmarshal(raw, &got)
	var rows, audits int
	tx.QueryRow(ctx, "select count(*) from web.signal_review where signal_id = $1", v4).Scan(&rows)
	tx.QueryRow(ctx, "select count(*) from web.audit_log where action = 'review' and target = $1 and at >= now()", fmt.Sprintf("signal:%d", v4)).Scan(&audits)
	if got.Verdict != "invalid" || got.Note == nil || *got.Note != note || rows != 1 || audits != 2 {
		t.Errorf("got %s rows=%d audits=%d", raw, rows, audits)
	}
	if tx.QueryRow(ctx, "select id from signals where source = 'bot-v3' limit 1").Scan(&v3) == nil {
		if _, err := upsertReview(ctx, tx, v3, uid, "valid", nil); err == nil {
			t.Error("v3 signal accepted")
		}
	}
}

func TestRequiredTablesNameTheirMigration(t *testing.T) {
	if requiredTables["web.signal_review"] != "2026-11-30-v4-mode-topics.sql" {
		t.Fatalf("web.signal_review must be checked at startup: %v", requiredTables)
	}
	if e := (&missingTable{"web.signal_review", "2026-11-30-v4-mode-topics.sql"}).Error(); !strings.Contains(e, "2026-11-30-v4-mode-topics.sql") {
		t.Fatal(e)
	}
}

func TestNewsCalendar(t *testing.T) {
	from, to := calendarWindow(time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)) // 01:00 WIB on Dec 5
	if from.Format(time.RFC3339) != "2026-12-04T17:00:00Z" || !to.Equal(from.AddDate(0, 0, 7)) {
		t.Fatalf("window %s .. %s", from, to)
	}
	down := false
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			w.WriteHeader(502)
			return
		}
		gotQuery = r.URL.Query()
		fmt.Fprint(w, `[{"id":"a:277494","time":"2026-12-10T13:30:00Z","name":"CPI m/m","unit":"percent","actual":null,"forecast":0.1,"previous":0.4}]`)
	}))
	defer srv.Close()
	n := newNews(srv.URL)
	ev, err := n.window(context.Background(), from, to)
	if err != nil || len(ev) != 1 || *ev[0].Consensus != 0.1 || ev[0].Actual != nil || ev[0].Time != "2026-12-10T13:30:00Z" {
		t.Fatalf("%+v %v", ev, err)
	}
	if gotQuery.Get("from") != "2026-12-04T17:00:00Z" || gotQuery.Get("countries") != "US" || gotQuery.Get("importance") != "high" {
		t.Fatalf("query %v", gotQuery)
	}
	down, n.at = true, time.Time{} // expire the cache, upstream fails: same window serves the cache
	if ev, err := n.window(context.Background(), from, to); err != nil || len(ev) != 1 {
		t.Fatalf("stale: %v %v", ev, err)
	}
	if _, err := n.window(context.Background(), from.AddDate(0, 0, 1), to.AddDate(0, 0, 1)); err == nil {
		t.Fatal("new window with upstream down must error")
	}
}
