package jellyfin

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"nuvio/internal/store"
)

func TestPublicUsersDoesNotEnumerateAccounts(t *testing.T) {
	st, err := store.Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateUser("alice", "secret", false); err != nil {
		t.Fatal(err)
	}
	a := &API{Store: st}
	rec := httptest.NewRecorder()
	a.handlePublicUsers(rec, httptest.NewRequest("GET", "/Users/Public", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "[]" {
		t.Fatalf("public users = %s, want []", got)
	}
}

func TestLoginReplacesSameDeviceToken(t *testing.T) {
	st, err := store.Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateUser("alice", "secret", false); err != nil {
		t.Fatal(err)
	}
	a := &API{Store: st}
	login := func(deviceID string) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"secret"}`))
		req.Header.Set("Authorization", `MediaBrowser Client="test", Device="tv", DeviceId="`+deviceID+`", Version="1.0.0"`)
		rec := httptest.NewRecorder()
		a.handleAuthenticate(rec, req)
		if rec.Code != 200 {
			t.Fatalf("login status = %d: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			AccessToken string `json:"AccessToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.AccessToken == "" {
			t.Fatal("login returned no access token")
		}
		return body.AccessToken
	}

	first := login("device-1")
	second := login("device-1")
	tv := login("device-2")
	if _, ok := st.UserByToken(first); ok {
		t.Fatal("previous token for the same device still authenticates")
	}
	if _, ok := st.UserByToken(second); !ok {
		t.Fatal("new token for the same device does not authenticate")
	}
	if _, ok := st.UserByToken(tv); !ok {
		t.Fatal("token for another device was revoked")
	}
}

func TestAuthenticateResponseShape(t *testing.T) {
	st, err := store.Open(t.TempDir(), "Test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreateUser("alice", "secret", false); err != nil {
		t.Fatal(err)
	}
	a := &API{Store: st}
	req := httptest.NewRequest("POST", "/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"secret"}`))
	rec := httptest.NewRecorder()
	a.handleAuthenticate(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		User struct {
			Id     string         `json:"Id"`
			Policy map[string]any `json:"Policy"`
		} `json:"User"`
		SessionInfo map[string]any `json:"SessionInfo"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.User.Id) != 32 {
		t.Fatalf("user id is not a simple UUID: %q", body.User.Id)
	}
	for _, key := range []string{
		"ForceRemoteSourceTranscoding", "EnableAllChannels", "RemoteClientBitrateLimit",
		"AuthenticationProviderId", "PasswordResetProviderId", "SyncPlayAccess",
	} {
		if _, ok := body.User.Policy[key]; !ok {
			t.Errorf("policy missing %s", key)
		}
	}
	for _, key := range []string{
		"PlayableMediaTypes", "UserId", "LastActivityDate", "LastPlaybackCheckIn",
		"IsActive", "SupportsMediaControl", "SupportsRemoteControl",
		"HasCustomDeviceName", "SupportedCommands", "PlayState", "Capabilities",
	} {
		if _, ok := body.SessionInfo[key]; !ok {
			t.Errorf("session info missing %s", key)
		}
	}
}
