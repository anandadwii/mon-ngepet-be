package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	roleViewer = iota
	roleOperator
	roleOwner
)

var roleRank = map[string]int{"viewer": roleViewer, "operator": roleOperator, "owner": roleOwner}

type user struct {
	ID       int64   `json:"telegram_id"`
	Name     string  `json:"display_name"`
	Username *string `json:"username"`
	Role     string  `json:"role"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if raw, ok := v.(json.RawMessage); ok {
		w.Write(raw)
		return
	}
	json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// errResp is an error that maps to an API error envelope.
type errResp struct {
	status    int
	code, msg string
}

func (e *errResp) Error() string { return e.msg }

func bad(code, msg string) *errResp { return &errResp{400, code, msg} }

// fail writes e as an envelope when it is an *errResp, otherwise logs it and returns 500.
func fail(w http.ResponseWriter, err error) {
	var e *errResp
	if errors.As(err, &e) {
		apiError(w, e.status, e.code, e.msg)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(w, 404, "not_found", "not found")
		return
	}
	log.Printf("internal: %v", err)
	apiError(w, 500, "internal", "internal error")
}

// sameOrigin is the CSRF check for mutating requests (spec §6.4).
func (a *app) sameOrigin(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Header.Get("Origin") == a.publicURL {
		return true
	}
	log.Printf("bad origin on %s %s: got %q, WEB_PUBLIC_URL is %q", r.Method, r.URL.Path, r.Header.Get("Origin"), a.publicURL)
	return false
}

func (a *app) authed(min int, f func(http.ResponseWriter, *http.Request, *user)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("sid")
		if err != nil {
			apiError(w, 401, "unauthenticated", "not logged in")
			return
		}
		lookup := a.session
		if lookup == nil {
			lookup = a.dbSession
		}
		u, err := lookup(r.Context(), c.Value)
		if errors.Is(err, pgx.ErrNoRows) {
			apiError(w, 401, "unauthenticated", "session expired")
			return
		} else if err != nil {
			fail(w, err)
			return
		}
		if !a.sameOrigin(r) {
			apiError(w, 403, "bad_origin", "origin mismatch")
			return
		}
		if roleRank[u.Role] < min {
			apiError(w, 403, "forbidden", "requires role "+roleName(min))
			return
		}
		f(w, r, u)
	})
}

// dbSession resolves a live session of an active user; pgx.ErrNoRows when there is none.
func (a *app) dbSession(ctx context.Context, sid string) (*user, error) {
	u := &user{}
	err := a.db.QueryRow(ctx, `select u.telegram_id, u.display_name, u.username, u.role
		from web.sessions s join web.users u using (telegram_id)
		where s.id = $1 and s.revoked_at is null and s.expires_at > now() and u.active`, sid).
		Scan(&u.ID, &u.Name, &u.Username, &u.Role)
	return u, err
}

func roleName(rank int) string {
	return [...]string{"viewer", "operator", "owner"}[rank]
}

// execer is satisfied by both the pool and a transaction.
type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func audit(ctx context.Context, q execer, uid *int64, action, target string, payload any) error {
	_, err := q.Exec(ctx, `insert into web.audit_log (telegram_id, action, target, payload) values ($1, $2, nullif($3, ''), $4)`,
		uid, action, target, payload)
	return err
}

// clientIP: behind Nginx Proxy Manager the peer is the proxy, so trust X-Real-IP.
// ponytail: header is trusted unconditionally; the container must only be reachable through the proxy.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// rateLimiter is a fixed one-minute window per key, in memory.
type rateLimiter struct {
	mu    sync.Mutex
	limit int
	win   map[string]*window
}

type window struct {
	start time.Time
	n     int
}

func newRateLimiter(perMin int) *rateLimiter {
	return &rateLimiter{limit: perMin, win: map[string]*window{}}
}

func (l *rateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.win[key]
	if w == nil || now.Sub(w.start) >= time.Minute {
		if len(l.win) > 10000 { // drop stale windows so the map can't grow without bound
			for k, v := range l.win {
				if now.Sub(v.start) >= time.Minute {
					delete(l.win, k)
				}
			}
		}
		w = &window{start: now}
		l.win[key] = w
	}
	w.n++
	return w.n <= l.limit
}

// ---- pagination

type cursor struct {
	C time.Time `json:"c,omitzero"`
	I int64     `json:"i"`
}

func encodeCursor(c cursor) *string {
	b, _ := json.Marshal(c)
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

func decodeCursor(s string) (*cursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	c := &cursor{}
	if err == nil {
		err = json.Unmarshal(b, c)
	}
	if err != nil {
		return nil, bad("invalid_param", "bad cursor")
	}
	return c, nil
}

// page reads rows of (id, time, json) fetched with limit+1 and returns at most limit items plus
// the cursor of the last returned row when more exist.
func page(rows pgx.Rows, limit int) ([]json.RawMessage, *string, error) {
	defer rows.Close()
	items := []json.RawMessage{}
	var curs []cursor
	for rows.Next() {
		var c cursor
		var raw json.RawMessage
		if err := rows.Scan(&c.I, &c.C, &raw); err != nil {
			return nil, nil, err
		}
		items, curs = append(items, raw), append(curs, c)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(items) <= limit {
		return items, nil, nil
	}
	return items[:limit], encodeCursor(curs[limit-1]), nil
}

func intParam(r *http.Request, name string, def, lo, hi int) (int, error) {
	s := r.URL.Query().Get(name)
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lo || n > hi {
		return 0, bad("invalid_param", name+" must be an integer in ["+strconv.Itoa(lo)+", "+strconv.Itoa(hi)+"]")
	}
	return n, nil
}

// decodeBody decodes a JSON body strictly (unknown fields rejected) into v.
func decodeBody(r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return &errResp{422, "invalid_args", "invalid body: " + err.Error()}
	}
	return nil
}
