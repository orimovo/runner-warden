package ghlink

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := configPath
	configPath = func(string) string { return filepath.Join(dir, "config.toml") }
	t.Cleanup(func() { configPath = old })
}

func TestSaveLoadRootOnly(t *testing.T) {
	testDir(t)
	if l, err := Load("x"); err != nil || l != nil || Token("x") != "" {
		t.Fatalf("no link: %v %v", l, err)
	}
	if err := Save("x", Link{Login: "me", Token: "gho_secret", Via: ViaDevice}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path("x"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	if Token("x") != "gho_secret" {
		t.Fatal("token not read back")
	}
	l := &Link{Login: "me", Token: "gho_secret"}
	if b, _ := json.Marshal(l.Info()); strings.Contains(string(b), "gho_secret") {
		t.Fatal("Info carries the token")
	}
	if err := os.Chmod(Path("x"), 0o644); err != nil { //nolint:gosec // the test makes it readable on purpose
		t.Fatal(err)
	}
	if _, err := Load("x"); err == nil {
		t.Fatal("a world-readable link must be refused")
	}
	if err := Remove("x"); err != nil || Token("x") != "" {
		t.Fatal("not removed")
	}
	if err := Remove("x"); err != nil {
		t.Fatal("removing nothing is fine")
	}
}

func TestMissing(t *testing.T) {
	if m := Missing([]string{"repo"}); len(m) != 1 || m[0] != "read:packages" {
		t.Fatalf("missing %v", m)
	}
	if m := Missing([]string{"unknown"}); m != nil {
		t.Fatal("fine-grained tokens report no scopes")
	}
}

func TestDeviceFlow(t *testing.T) {
	var polls atomic.Int32
	denied := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "cid" {
			http.Error(w, "bad client", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/login/device/code":
			if r.Form.Get("scope") != "repo read:packages" {
				t.Errorf("scope %q", r.Form.Get("scope"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "dc", "user_code": "ABCD-1234", "verification_uri": "https://github.com/login/device", "expires_in": 60, "interval": 1})
		case "/login/oauth/access_token":
			if r.Form.Get("device_code") != "dc" {
				t.Errorf("device code %q", r.Form.Get("device_code"))
			}
			switch {
			case denied:
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "access_denied"})
			case polls.Add(1) < 2:
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "authorization_pending"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_x", "scope": "repo,read:packages"})
			}
		}
	}))
	defer srv.Close()
	oldURL := GitHubURL
	GitHubURL = srv.URL
	t.Cleanup(func() { GitHubURL = oldURL })
	t.Setenv("RUNNER_WARDEN_GITHUB_CLIENT_ID", "cid")
	if !HasOwnSignIn() {
		t.Fatal("client id from the environment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dc, err := StartDevice(ctx, nil)
	if err != nil || dc.UserCode != "ABCD-1234" {
		t.Fatalf("start: %+v %v", dc, err)
	}
	tok, err := WaitDevice(ctx, dc)
	if err != nil || tok != "gho_x" || polls.Load() != 2 {
		t.Fatalf("wait: %q %v polls %d", tok, err, polls.Load())
	}
	denied = true
	if _, err := WaitDevice(ctx, dc); !errors.Is(err, ErrDenied) {
		t.Fatalf("denied: %v", err)
	}
}
