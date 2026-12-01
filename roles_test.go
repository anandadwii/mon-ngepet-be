package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRoleMatrix drives the real routes with a fake session lookup. Every case is decided by
// auth, origin, role or body shape before any DB access (spec §6.4 role matrix).
func TestRoleMatrix(t *testing.T) {
	const origin = "https://web.example"
	a := &app{publicURL: origin, login: newRateLimiter(10)}
	a.session = func(_ context.Context, sid string) (*user, error) {
		return &user{ID: 1, Name: sid, Role: sid}, nil // the cookie value is the role
	}
	h := a.routes()
	cases := []struct {
		role, method, path, body string
		noOrigin                 bool
		want                     int
		code                     string
	}{
		{"", "GET", "/api/v1/me", "", false, 401, "unauthenticated"},
		{"viewer", "GET", "/api/v1/me", "", false, 200, ""},
		// commands: operator for pause/resume/cancel/propose, owner for the rest
		{"viewer", "POST", "/api/v1/commands", `{"type":"pause","args":{}}`, false, 403, "forbidden"},
		{"operator", "POST", "/api/v1/commands", `{"type":"pause","args":{"x":1}}`, false, 422, "invalid_args"},
		{"operator", "POST", "/api/v1/commands", `{"type":"cancel","args":{}}`, false, 422, "invalid_args"},
		{"operator", "POST", "/api/v1/commands", `{"type":"propose","args":{}}`, false, 422, "invalid_args"},
		{"operator", "POST", "/api/v1/commands", `{"type":"set_forward_mode","args":{"mode":"safe"}}`, false, 403, "forbidden"},
		{"operator", "POST", "/api/v1/commands", `{"type":"activate","args":{"config_id":1}}`, false, 403, "forbidden"},
		{"operator", "POST", "/api/v1/commands", `{"type":"reject","args":{"config_id":1}}`, false, 403, "forbidden"},
		{"owner", "POST", "/api/v1/commands", `{"type":"activate","args":{}}`, false, 422, "invalid_args"},
		{"operator", "POST", "/api/v1/commands", `{"type":"set_muted","args":{"mode":"safe","muted":true}}`, false, 403, "forbidden"},
		{"owner", "POST", "/api/v1/commands", `{"type":"set_muted","args":{}}`, false, 422, "invalid_args"},
		{"owner", "POST", "/api/v1/commands", `{"type":"pause","args":{}}`, true, 403, "bad_origin"},
		// review: operator writes, validation before any DB call
		{"viewer", "PUT", "/api/v1/signals/5/review", `{"verdict":"valid"}`, false, 403, "forbidden"},
		{"viewer", "DELETE", "/api/v1/signals/5/review", "", false, 403, "forbidden"},
		{"operator", "PUT", "/api/v1/signals/5/review", `{"verdict":"maybe"}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/signals/5/review", `{"verdict":"valid","note":"` + strings.Repeat("é", 501) + `"}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/signals/5/review", `{"verdict":"valid","x":1}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/signals/abc/review", `{"verdict":"valid"}`, false, 404, "not_found"},
		// chart drawings: operator writes, validation before any DB call
		{"viewer", "PUT", "/api/v1/chart/drawings/d1", `{"data":{}}`, false, 403, "forbidden"},
		{"viewer", "DELETE", "/api/v1/chart/drawings/d1", "", false, 403, "forbidden"},
		{"operator", "PUT", "/api/v1/chart/drawings/d1", `{"data":[1]}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/chart/drawings/d1", `{"data":"x"}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/chart/drawings/d1", `{}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/chart/drawings/" + strings.Repeat("a", 65), `{"data":{}}`, false, 422, "invalid_args"},
		{"operator", "PUT", "/api/v1/chart/drawings/d1", `{"data":{"s":"` + strings.Repeat("a", 32768) + `"}}`, false, 422, "invalid_args"},
		// team and audit: owner only
		{"operator", "GET", "/api/v1/users", "", false, 403, "forbidden"},
		{"operator", "POST", "/api/v1/users", `{}`, false, 403, "forbidden"},
		{"operator", "PATCH", "/api/v1/users/5", `{"role":"owner"}`, false, 403, "forbidden"},
		{"operator", "GET", "/api/v1/audit", "", false, 403, "forbidden"},
		{"owner", "POST", "/api/v1/users", `{"telegram_id":5,"display_name":"","role":"viewer"}`, false, 422, "invalid_args"},
		{"owner", "PATCH", "/api/v1/users/5", `{}`, false, 422, "invalid_args"},
		{"owner", "GET", "/api/v1/audit?cursor=!!", "", false, 400, "invalid_param"},
		// reads: viewer, with scope guards
		{"viewer", "GET", "/api/v1/signals", "", false, 400, "missing_scope"},
		{"viewer", "GET", "/api/v1/performance/breakdown?source=bot-v3&mode=safe&dim=zone_kind", "", false, 400, "v4_only"},
		{"viewer", "GET", "/api/v1/market/bars?tf=M2", "", false, 400, "invalid_param"},
		{"viewer", "POST", "/api/v1/auth/logout", "", true, 403, "bad_origin"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		if c.role != "" {
			req.AddCookie(&http.Cookie{Name: "sid", Value: c.role})
		}
		if !c.noOrigin {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%s %s %s: got %d %s, want %d %s", c.role, c.method, c.path, rec.Code, rec.Body, c.want, c.code)
		}
	}
}

func TestOriginURLNormalized(t *testing.T) {
	for _, in := range []string{"https://web.example", "https://web.example/", " https://web.example\r", `"https://web.example"`} {
		if got := originURL(in); got != "https://web.example" {
			t.Errorf("%q -> %q", in, got)
		}
	}
}
