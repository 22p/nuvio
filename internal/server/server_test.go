package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nuvio/internal/store"
)

func TestCanonicalAPIPath(t *testing.T) {
	cases := map[string]string{
		"/items": "/Items",
		"/items/39374607-622e-3258-f02c-addfa03e9c09/Images/Primary": "/Items/39374607-622e-3258-f02c-addfa03e9c09/Images/Primary",
		"/items/abc/Images/Backdrop/0":                               "/Items/abc/Images/Backdrop/0",
		"/users/abc/views":                                           "/Users/abc/Views",
		"/users/abc/items/latest":                                    "/Users/abc/Items/Latest",
		"/userviews":                                                 "/UserViews",
		"/useritems/resume":                                          "/UserItems/Resume",
		"/userplayeditems/abc":                                       "/UserPlayedItems/abc",
		"/userfavoriteitems/abc":                                     "/UserFavoriteItems/abc",
		"/shows/abc/nextup":                                          "/Shows/abc/NextUp",
		"/search/hints":                                              "/Search/Hints",
		"/system/info/public":                                        "/System/Info/Public",
		"/displaypreferences/usersettings":                           "/DisplayPreferences/usersettings",
		"/videos/abc/stream":                                         "/Videos/abc/stream",
		"/videos/abc/master.m3u8":                                    "/Videos/abc/master.m3u8",
		"/genres":                                                    "/Genres",
		"/persons":                                                   "/Persons",
		"/sessions/playing":                                          "/Sessions/Playing",
		// The private frontend API must not be rewritten: "sessions" is also a
		// Jellyfin literal, and /api/app/Sessions does not exist.
		"/api/app/sessions":     "/api/app/sessions",
		"/api/app/sessions/abc": "/api/app/sessions/abc",
		"/api/setup":            "/api/setup",
		// SPA routes keep their casing, otherwise client side routing breaks.
		"/users":  "/users",
		"/search": "/search",
		"/library/d285532134e62accb1f8ee105c2daa34": "/library/d285532134e62accb1f8ee105c2daa34",
		"/item/abc": "/item/abc",
		"/settings": "/settings",
		"/":         "/",
	}
	for in, want := range cases {
		if got := canonicalAPIPath(in); got != want {
			t.Fatalf("canonicalAPIPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// The middleware must actually reach the registered pattern, which is what
// makes lower-case image URLs work.
func TestAPIPathCaseMiddleware(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("image"))
	})
	mux.HandleFunc("GET /Items/{itemId}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte("item"))
	})
	h := withAPIPathCase(mux)

	for path, want := range map[string]string{
		"/items/abc/Images/Primary": "image",
		"/items/abc":                "item",
		"/Items/abc":                "item",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || rec.Body.String() != want {
			t.Fatalf("%s = %d %q, want 200 %q", path, rec.Code, rec.Body.String(), want)
		}
	}
}

// Regression: the path normaliser turned /api/app/sessions into
// /api/app/Sessions, so the device list fell through to the 404 handler.
func TestAPIPathCaseLeavesPrivateAPIAlone(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/app/sessions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("sessions"))
	})
	mux.HandleFunc("DELETE /api/app/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	})
	h := withAPIPathCase(mux)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/app/sessions", nil))
	if rec.Code != 200 || rec.Body.String() != "sessions" {
		t.Fatalf("GET /api/app/sessions = %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/app/sessions/abc", nil))
	if rec.Code != 204 {
		t.Fatalf("DELETE /api/app/sessions/abc = %d", rec.Code)
	}
}

func TestCodecListed(t *testing.T) {
	out := ` V....D libx264              libx264 H.264 (codec h264)
 V....D h264_vaapi           H.264/AVC (VAAPI) (codec h264)
 V....D libsvtav1            SVT-AV1 encoder (codec av1)`
	for _, name := range []string{"libx264", "h264_vaapi", "libsvtav1"} {
		if !codecListed(out, name) {
			t.Fatalf("%s should be listed", name)
		}
	}
	for _, name := range []string{"h264_qsv", "libx265", ""} {
		if codecListed(out, name) {
			t.Fatalf("%s should not be listed", name)
		}
	}
}

func TestLooksLikeAPIPath(t *testing.T) {
	cases := map[string]bool{
		"/Sessions":             true,
		"/Devices":              true,
		"/QuickConnect/Enabled": true,
		"/Plugins":              true,
		"/Library/MediaFolders": true,
		"/library/0123456789abcdef0123456789abcdef": false,
		"/search":    false,
		"/users":     false,
		"/settings":  false,
		"/item/abc":  false,
		"/watch/abc": false,
		"/":          false,
	}
	for path, want := range cases {
		if got := looksLikeAPIPath(path); got != want {
			t.Errorf("looksLikeAPIPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func testAuthHeader(token string) string {
	return `MediaBrowser Client="test", Device="test", DeviceId="test-device", Version="1.0.0", Token="` + token + `"`
}

func TestPasswordChangeRevokesOtherSessions(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.Store.CreateUser("alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Store.IssueToken(u.ID, store.SessionMeta{DeviceID: "web"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.Store.IssueToken(u.ID, store.SessionMeta{DeviceID: "tv"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/app/password", strings.NewReader(`{"current":"secret","new":"new-secret"}`))
	req.Header.Set("Authorization", testAuthHeader(current))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := s.Store.UserByToken(current); !ok {
		t.Fatal("current session was revoked")
	}
	if _, ok := s.Store.UserByToken(other); ok {
		t.Fatal("another session survived the password change")
	}
}

func TestAdminPasswordChangeRevokesTargetSessions(t *testing.T) {
	s, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	admin, err := s.Store.CreateUser("admin", "secret", true)
	if err != nil {
		t.Fatal(err)
	}
	target, err := s.Store.CreateUser("bob", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	adminToken, err := s.Store.IssueToken(admin.ID, store.SessionMeta{DeviceID: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	targetToken, err := s.Store.IssueToken(target.ID, store.SessionMeta{DeviceID: "bob"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPut, "/api/admin/users/"+target.ID, strings.NewReader(`{"password":"reset-secret"}`))
	req.Header.Set("Authorization", testAuthHeader(adminToken))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := s.Store.UserByToken(targetToken); ok {
		t.Fatal("target user's session survived the reset")
	}
	if _, ok := s.Store.UserByToken(adminToken); !ok {
		t.Fatal("administrator's own session was revoked")
	}

	// An administrator changing their own password through the same endpoint
	// keeps the session that made the request.
	req = httptest.NewRequest(http.MethodPut, "/api/admin/users/"+admin.ID, strings.NewReader(`{"password":"admin-secret"}`))
	req.Header.Set("Authorization", testAuthHeader(adminToken))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("self change status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := s.Store.UserByToken(adminToken); !ok {
		t.Fatal("self password change revoked the current session")
	}
}
