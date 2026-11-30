package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const sessionTTL = 7 * 24 * time.Hour

// verifyTelegram checks Telegram Login Widget data: hash = hex(HMAC-SHA256(key = SHA256(bot token),
// data-check-string)), where the data-check-string is every received field except hash, as sorted
// "key=value" lines. It returns the user id and auth_date.
func verifyTelegram(body []byte, botToken string) (id, authDate int64, fields map[string]string, err error) {
	invalid := &errResp{401, "invalid_login", "invalid Telegram login data"}
	var raw map[string]any
	d := json.NewDecoder(strings.NewReader(string(body)))
	d.UseNumber()
	if d.Decode(&raw) != nil {
		return 0, 0, nil, invalid
	}
	fields = map[string]string{}
	for k, v := range raw {
		switch v := v.(type) {
		case string:
			fields[k] = v
		case json.Number:
			fields[k] = v.String()
		default:
			return 0, 0, nil, invalid
		}
	}
	hash := fields["hash"]
	delete(fields, "hash")
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, len(keys))
	for i, k := range keys {
		lines[i] = k + "=" + fields[k]
	}
	secret := sha256.Sum256([]byte(botToken))
	mac := hmac.New(sha256.New, secret[:])
	mac.Write([]byte(strings.Join(lines, "\n")))
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(strings.ToLower(hash))) {
		return 0, 0, nil, invalid
	}
	id, err1 := strconv.ParseInt(fields["id"], 10, 64)
	authDate, err2 := strconv.ParseInt(fields["auth_date"], 10, 64)
	if err1 != nil || err2 != nil || fields["first_name"] == "" {
		return 0, 0, nil, invalid
	}
	return id, authDate, fields, nil
}

func (a *app) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: "sid", Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure:   strings.HasPrefix(a.publicURL, "https://"), // plain http only for local dev
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *app) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(r) {
		apiError(w, 403, "bad_origin", "origin mismatch")
		return
	}
	if !a.login.allow(clientIP(r), time.Now()) {
		apiError(w, 429, "rate_limited", "too many login attempts, wait a minute")
		return
	}
	var body json.RawMessage
	if err := decodeBody(r, &body); err != nil {
		fail(w, err)
		return
	}
	id, authDate, fields, err := verifyTelegram(body, a.botToken)
	if err != nil {
		fail(w, err)
		return
	}
	if time.Since(time.Unix(authDate, 0)) > 24*time.Hour {
		apiError(w, 401, "login_expired", "Telegram login is older than 24 h, sign in again")
		return
	}
	ctx := r.Context()
	username := fields["username"]
	u := &user{}
	err = a.db.QueryRow(ctx, `update web.users set username = coalesce(nullif($2, ''), username)
		where telegram_id = $1 and active returning telegram_id, display_name, username, role`, id, username).
		Scan(&u.ID, &u.Name, &u.Username, &u.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		var known *int64
		a.db.QueryRow(ctx, "select telegram_id from web.users where telegram_id = $1", id).Scan(&known)
		payload := map[string]any{"telegram_id": id, "username": username, "first_name": fields["first_name"]}
		if err := audit(ctx, a.db, known, "login_denied", "user:"+strconv.FormatInt(id, 10), payload); err != nil {
			fail(w, err)
			return
		}
		apiError(w, 403, "not_allowed", "this Telegram account is not on the team")
		return
	} else if err != nil {
		fail(w, err)
		return
	}
	b := make([]byte, 32)
	rand.Read(b)
	sid := base64.RawURLEncoding.EncodeToString(b)
	if _, err := a.db.Exec(ctx, "insert into web.sessions (id, telegram_id, expires_at) values ($1, $2, now() + $3::interval)",
		sid, u.ID, "7 days"); err != nil {
		fail(w, err)
		return
	}
	if err := audit(ctx, a.db, &u.ID, "login", "", nil); err != nil {
		fail(w, err)
		return
	}
	a.setSessionCookie(w, sid, int(sessionTTL.Seconds()))
	writeJSON(w, 200, u)
}

func (a *app) handleLogout(w http.ResponseWriter, r *http.Request, u *user) {
	c, _ := r.Cookie("sid")
	if _, err := a.db.Exec(r.Context(), "update web.sessions set revoked_at = now() where id = $1", c.Value); err != nil {
		fail(w, err)
		return
	}
	if err := audit(r.Context(), a.db, &u.ID, "logout", "", nil); err != nil {
		fail(w, err)
		return
	}
	a.setSessionCookie(w, "", -1)
	w.WriteHeader(204)
}
