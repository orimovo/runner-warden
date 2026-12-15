package ghlink

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/orimovo/runner-warden/internal/github"
)

func refreshServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	testDir(t)
	srv := httptest.NewServer(handler)
	old := GitHubURL
	GitHubURL = srv.URL
	t.Cleanup(func() { GitHubURL = old; srv.Close() })
}

func dueLink() Link {
	return Link{Login: "me", Token: "access-old", Via: ViaDevice, LinkedAt: time.Now().UTC(), Scopes: []string{"repo"},
		Renewal: Renewal{ClientID: "issuer", RefreshToken: "refresh-old", ExpiresAt: time.Now().Add(5 * time.Minute)}}
}

func TestRotateDeviceLink(t *testing.T) {
	var calls atomic.Int32
	refreshServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/login/oauth/access_token" || r.URL.RawQuery != "" || r.PostFormValue("client_id") != "issuer" || r.PostFormValue("grant_type") != "refresh_token" || r.PostFormValue("refresh_token") != "refresh-old" {
			t.Error("incorrect refresh request")
		}
		calls.Add(1)
		fmt.Fprint(w, `{"access_token":"access-new","refresh_token":"refresh-new","expires_in":28800}`)
	})
	l := dueLink()
	if err := Save("x", l); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := writePrivate(file, []byte("independent")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, changed, err := Refresh(t.Context(), "x", file); err != nil || changed {
				t.Errorf("unexpected result %v %v", changed, err)
			}
		})
	}
	wg.Wait()
	got, err := Load("x")
	if err != nil || got == nil || calls.Load() != 1 || got.Token != "access-new" || got.RefreshToken != "refresh-new" || time.Until(got.ExpiresAt) < 7*time.Hour || !got.LinkedAt.Equal(l.LinkedAt) || got.Login != l.Login || got.ClientID != "issuer" {
		t.Fatalf("rotation failed: calls=%d error=%v", calls.Load(), err)
	}
	if b, err := gh.Token(file); err != nil || b != "independent" {
		t.Fatal("unrelated token changed")
	}
	if b, err := json.Marshal(got.Info()); err != nil || strings.Contains(string(b), "refresh") || strings.Contains(string(b), "access-new") {
		t.Fatal("credential in status")
	}
}

func TestRefreshRetryAndSetupCopy(t *testing.T) {
	var calls atomic.Int32
	refreshServer(t, func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"error":"bad_refresh_token","error_description":"refresh-old"}`)
		case 3:
			fmt.Fprint(w, `{"access_token":"partial"}`)
		default:
			fmt.Fprint(w, `{"access_token":"next","refresh_token":"next-refresh","expires_in":28800}`)
		}
	})
	file := filepath.Join(t.TempDir(), "token")
	l := dueLink()
	l.ExpiresAt = time.Now().Add(-time.Hour)
	if err := Save("x", l); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(file, []byte(l.Token)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		renewed, changed, err := Refresh(t.Context(), "x", file)
		if err == nil || strings.Contains(err.Error(), l.RefreshToken) || changed || renewed || Token("x") != l.Token {
			t.Fatal("failed exchange damaged link or leaked credentials")
		}
	}
	renewed, changed, err := Refresh(t.Context(), "x", file)
	if err != nil || !renewed || !changed || Token("x") != "next" {
		t.Fatal("expired link did not recover")
	}
	if b, err := gh.Token(file); err != nil || b != "next" {
		t.Fatal("setup token stale")
	}
	if renewed, changed, err = Refresh(t.Context(), "x", file); err != nil || renewed || changed || calls.Load() != 4 {
		t.Fatal("duplicate restart or exchange")
	}
}

func TestRefreshSkipsLegacyAndCLI(t *testing.T) {
	refreshServer(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected exchange") })
	for _, via := range []string{ViaGH, ViaDevice} {
		l := dueLink()
		l.Via = via
		if via == ViaDevice {
			l.Renewal = Renewal{}
		}
		if err := Save("x", l); err != nil {
			t.Fatal(err)
		}
		if renewed, changed, err := Refresh(t.Context(), "x", ""); err != nil || renewed || changed || Token("x") != l.Token {
			t.Fatal("existing login changed")
		}
	}
}

func TestSecondRotationAfterReload(t *testing.T) {
	var calls atomic.Int32
	refreshServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.PostFormValue("refresh_token") != fmt.Sprintf("refresh-%d", n-1) {
			t.Error("reused an old refresh token")
		}
		fmt.Fprintf(w, `{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":28800}`, n, n)
	})
	file := filepath.Join(t.TempDir(), "token")
	l := dueLink()
	l.RefreshToken = "refresh-0"
	if err := writePrivate(file, []byte(l.Token)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		l.ExpiresAt = time.Now()
		if err := Save("x", l); err != nil {
			t.Fatal(err)
		}
		if renewed, changed, err := Refresh(t.Context(), "x", file); err != nil || !renewed || !changed {
			t.Fatalf("rotation %d: %v", i, err)
		}
		next, err := Load("x")
		if err != nil || next == nil || next.Token != fmt.Sprintf("access-%d", i) || next.RefreshToken != fmt.Sprintf("refresh-%d", i) {
			t.Fatalf("reload %d: %v", i, err)
		}
		l = *next
	}
}
