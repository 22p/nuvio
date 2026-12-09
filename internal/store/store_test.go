package store

import (
	"slices"
	"testing"
	"time"

	"nuvio/internal/model"
)

func TestAuthTokensAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "Test")
	if err != nil {
		t.Fatal(err)
	}
	if s.SetupComplete() {
		t.Fatal("fresh store should not be set up")
	}
	u, err := s.CreateUser("alice", "secret", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("ALICE", "other", false); err == nil {
		t.Fatal("duplicate user accepted")
	}
	if _, ok := s.Authenticate("alice", "wrong"); ok {
		t.Fatal("wrong password accepted")
	}
	got, ok := s.Authenticate("alice", "secret")
	if !ok || got.ID != u.ID {
		t.Fatal("valid login failed")
	}
	if !got.HasPassword {
		t.Fatal("authenticated user should report a password")
	}
	if found, ok := s.FindUser(u.ID); !ok || !found.HasPassword {
		t.Fatal("looked-up user should report a password")
	}
	tok, err := s.IssueToken(u.ID, SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.UserByToken(tok); !ok {
		t.Fatal("token did not resolve")
	}
	s.SetProgress(u.ID, "movie1", 12_000_000, false)
	s.SetFavorite(u.ID, "movie1", true)
	s.SetPlayed(u.ID, "movie2", true)
	s.UpdateSettings(func(st *model.ServerSettings) {
		st.MetadataLanguage = "en-US"
		st.TMDBAPIKey = "test-key"
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dir, "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.SetupComplete() {
		t.Fatal("users not persisted")
	}
	if _, ok := reopened.UserByToken(tok); !ok {
		t.Fatal("token not persisted")
	}
	ud := reopened.GetUserData(u.ID, "movie1")
	if ud.PositionTicks != 12_000_000 || !ud.Favorite {
		t.Fatalf("user data not persisted: %+v", ud)
	}
	if !reopened.GetUserData(u.ID, "movie2").Played {
		t.Fatal("played state not persisted")
	}
	if st := reopened.Settings(); st.MetadataLanguage != "en-US" || st.TMDBAPIKey != "test-key" {
		t.Fatalf("settings not persisted: %+v", st)
	}

	reopened.RevokeToken(tok)
	if _, ok := reopened.UserByToken(tok); ok {
		t.Fatal("revoked token still valid")
	}
}

func TestProgressStateMachine(t *testing.T) {
	s, err := Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.CreateUser("bob", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	s.SetProgress(u.ID, "m", 5_000_000, false)
	if ud := s.GetUserData(u.ID, "m"); ud.PositionTicks != 5_000_000 || ud.Played {
		t.Fatalf("initial progress: %+v", ud)
	}
	s.SetProgress(u.ID, "m", 5_000_000, true)
	ud := s.GetUserData(u.ID, "m")
	if !ud.Played || ud.PositionTicks != 0 || ud.PlayCount != 1 {
		t.Fatalf("finished state: %+v", ud)
	}
	// A progress report must never clear the explicit watched flag; only
	// SetPlayed(false) does that.
	s.SetProgress(u.ID, "m", 1_000_000, false)
	ud = s.GetUserData(u.ID, "m")
	if !ud.Played || ud.PositionTicks != 1_000_000 || ud.PlayCount != 1 {
		t.Fatalf("progress report cleared played: %+v", ud)
	}
	if slices.Contains(s.ResumableIDs(u.ID), "m") {
		t.Fatal("played item must not be resumable")
	}
	// Un-watching explicitly clears the flag and progress can resume again.
	s.SetPlayed(u.ID, "m", false)
	s.SetProgress(u.ID, "m", 1_000_000, false)
	ud = s.GetUserData(u.ID, "m")
	if ud.Played || ud.PositionTicks != 1_000_000 || ud.PlayCount != 1 {
		t.Fatalf("unwatch state: %+v", ud)
	}
	if !slices.Contains(s.ResumableIDs(u.ID), "m") {
		t.Fatal("resumable item missing")
	}
	s.SetPlayed(u.ID, "m", true)
	if ud := s.GetUserData(u.ID, "m"); !ud.Played || ud.PositionTicks != 0 || ud.PlayCount != 2 {
		t.Fatalf("mark played again: %+v", ud)
	}
}

func TestItemsLibrariesAndScanTime(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "Test")
	if err != nil {
		t.Fatal(err)
	}
	lib, err := s.AddLibrary("Movies", model.LibraryMovies, []string{"/media/movies"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if libs := s.Libraries(); len(libs) != 1 || libs[0].Name != "Movies" {
		t.Fatalf("libraries: %+v", libs)
	}
	items := []*model.Item{
		{ID: "m1", Type: model.TypeMovie, Name: "One", LibraryID: lib.ID, PosterURL: "https://image.tmdb.org/x.jpg"},
		{ID: "m2", Type: model.TypeMovie, Name: "Two", LibraryID: lib.ID},
	}
	if err := s.ReplaceItems(items); err != nil {
		t.Fatal(err)
	}
	if s.ItemCount() != 2 || s.LastScan().IsZero() {
		t.Fatalf("items=%d scan=%v", s.ItemCount(), s.LastScan())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := reopened.Items()
	if err != nil || len(loaded) != 2 {
		t.Fatalf("loaded %d items (%v)", len(loaded), err)
	}
	if reopened.LastScan().IsZero() {
		t.Fatal("last scan not persisted")
	}
	if err := reopened.RemoveLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if reopened.ItemCount() != 0 || len(reopened.Libraries()) != 0 {
		t.Fatal("library removal did not clear items")
	}
}

func TestEnsureDemoLibraryKeepsFixedID(t *testing.T) {
	s, err := Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lib := &model.Library{ID: "demo-movies", Name: "Demo", Type: model.LibraryMovies, AddedAt: time.Now(), Demo: true}
	if !s.EnsureLibrary(lib) {
		t.Fatal("demo library not inserted")
	}
	if s.EnsureLibrary(lib) {
		t.Fatal("duplicate demo library inserted")
	}
	if libs := s.Libraries(); len(libs) != 1 || libs[0].ID != "demo-movies" {
		t.Fatalf("libraries: %+v", libs)
	}
}

func TestUserPolicyAndDeletion(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	u, err := s.CreateUser("viewer", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	if !u.AllowTranscode || !u.AllowRemux {
		t.Fatal("new users should allow transcode and remux by default")
	}
	if err := s.UpdateUserPolicy(u.ID, []string{"lib1", "lib2"}, false, true); err != nil {
		t.Fatal(err)
	}
	got, ok := s.FindUser(u.ID)
	if !ok {
		t.Fatal("user missing after policy update")
	}
	if len(got.AllowedLibraries) != 2 || got.AllowTranscode || !got.AllowRemux {
		t.Fatalf("policy not persisted: %+v", got)
	}
	tok, err := s.IssueToken(u.ID, SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	viaToken, ok := s.UserByToken(tok)
	if !ok || len(viaToken.AllowedLibraries) != 2 || viaToken.AllowTranscode || !viaToken.AllowRemux {
		t.Fatalf("token lookup lost the policy: %+v", viaToken)
	}
	if err := s.DeleteUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.FindUser(u.ID); ok {
		t.Fatal("deleted user still resolves")
	}
	if err := s.DeleteUser(u.ID); err != ErrUserNotFound {
		t.Fatalf("second delete = %v, want ErrUserNotFound", err)
	}
}

func TestAdminCount(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.CreateUser("root", "secret", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("second", "secret", true); err != nil {
		t.Fatal(err)
	}
	if n := s.AdminCount(); n != 2 {
		t.Fatalf("AdminCount = %d, want 2", n)
	}
}

func TestDeviceSessions(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser("alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.IssueToken(u.ID, SessionMeta{
		DeviceName: "Linux · Chrome", Client: "Nuvio Web", Version: "1.0.0", Address: "193.32.150.107",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.IssueToken(u.ID, SessionMeta{
		DeviceName: "Android · Chrome", Client: "Jellyfin", Address: "45.147.50.199",
	})
	if err != nil {
		t.Fatal(err)
	}

	list := s.Sessions(u.ID, first)
	if len(list) != 2 {
		t.Fatalf("Sessions = %d, want 2", len(list))
	}
	if !list[0].Current || list[0].DeviceName != "Linux · Chrome" {
		t.Fatalf("current session should come first: %+v", list[0])
	}
	var other Session
	for _, sess := range list {
		if !sess.Current {
			other = sess
		}
	}
	if other.ID == "" || other.DeviceName != "Android · Chrome" || other.Address != "45.147.50.199" {
		t.Fatalf("unexpected second session: %+v", other)
	}

	if s.RevokeSession("not-alice", other.ID) {
		t.Fatal("revoked a session belonging to another user")
	}
	if !s.RevokeSession(u.ID, other.ID) {
		t.Fatal("RevokeSession failed")
	}
	if _, ok := s.UserByToken(second); ok {
		t.Fatal("revoked token still authenticates")
	}
	if _, ok := s.UserByToken(first); !ok {
		t.Fatal("current token was revoked")
	}
	if n := len(s.Sessions(u.ID, first)); n != 1 {
		t.Fatalf("Sessions after revoke = %d, want 1", n)
	}
}

func TestIssueTokenReplacesSameDeviceSession(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser("alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "web-1"})
	if err != nil {
		t.Fatal(err)
	}
	tv, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "tv-1"})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "web-1"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.CreateUser("bob", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	bobToken, err := s.IssueToken(bob.ID, SessionMeta{DeviceID: "web-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.UserByToken(old); ok {
		t.Fatal("previous token for the same device still authenticates")
	}
	if _, ok := s.UserByToken(fresh); !ok {
		t.Fatal("new token for the same device does not authenticate")
	}
	if _, ok := s.UserByToken(tv); !ok {
		t.Fatal("token for another device was revoked")
	}
	if _, ok := s.UserByToken(bobToken); !ok {
		t.Fatal("another user's token on the same device was revoked")
	}

	// Clients without a device id have nothing to key the replacement on.
	a, err := s.IssueToken(u.ID, SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.IssueToken(u.ID, SessionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.UserByToken(a); !ok {
		t.Fatal("device-less token was revoked")
	}
	if _, ok := s.UserByToken(b); !ok {
		t.Fatal("second device-less token was revoked")
	}
}

func TestRevokeUserTokensKeepsCurrent(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser("alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateUser("bob", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "b"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.IssueToken(u.ID, SessionMeta{DeviceID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.IssueToken(other.ID, SessionMeta{DeviceID: "a"})
	if err != nil {
		t.Fatal(err)
	}

	if n := s.RevokeUserTokens(u.ID, b); n != 2 {
		t.Fatalf("RevokeUserTokens kept current = %d, want 2", n)
	}
	if _, ok := s.UserByToken(a); ok {
		t.Fatal("session a survived")
	}
	if _, ok := s.UserByToken(c); ok {
		t.Fatal("session c survived")
	}
	if _, ok := s.UserByToken(b); !ok {
		t.Fatal("current session was revoked")
	}
	if _, ok := s.UserByToken(bob); !ok {
		t.Fatal("another user's session was revoked")
	}

	if n := s.RevokeUserTokens(u.ID, ""); n != 1 {
		t.Fatalf("RevokeUserTokens all = %d, want 1", n)
	}
	if _, ok := s.UserByToken(b); ok {
		t.Fatal("session b survived full revocation")
	}
	if n := s.RevokeUserTokens("", ""); n != 0 {
		t.Fatalf("RevokeUserTokens with no user = %d", n)
	}
}

func TestRefreshSessionMetadata(t *testing.T) {
	s, err := Open(t.TempDir(), "Nuvio")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.CreateUser("alice", "secret", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.IssueToken(u.ID, SessionMeta{
		DeviceName: "Linux · Chrome", Client: "Nuvio Web", Version: ".0.0", Address: "1.2.3.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.RefreshSession(tok, SessionMeta{Version: "1.0.0"})
	got := s.Sessions(u.ID, tok)[0]
	if got.Version != "1.0.0" {
		t.Fatalf("version = %q, want 1.0.0", got.Version)
	}
	if got.DeviceName != "Linux · Chrome" || got.Client != "Nuvio Web" || got.Address != "1.2.3.4" {
		t.Fatalf("empty fields clobbered stored data: %+v", got)
	}
	s.RefreshSession("missing-token", SessionMeta{Version: "9.9.9"})
}

// WAL keeps readers concurrent; NORMAL synchronous avoids an fsync per commit,
// which is the usual trade-off for a local SQLite-backed server.
func TestSQLiteUsesWALAndNormalSynchronous(t *testing.T) {
	s, err := Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var sync int
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&sync); err != nil {
		t.Fatal(err)
	}
	if sync != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", sync)
	}
}
