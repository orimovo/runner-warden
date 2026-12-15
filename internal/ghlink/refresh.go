package ghlink

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	gh "github.com/orimovo/runner-warden/internal/github"
)

// Credentials carries the full result of a device sign-in on the host.
type Credentials struct {
	Token string
	Renewal
}

// Renewal is private to the login request and the root-only link file.
// Use the issuing client ID even if the CLI and daemon environments differ.
type Renewal struct {
	ClientID     string    `json:"client_id,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
}

func (r deviceResp) credentials() Credentials {
	c := Credentials{Token: r.AccessToken}
	if r.RefreshToken != "" && r.ExpiresIn > 0 {
		c.Renewal = Renewal{ClientID: clientID(), RefreshToken: r.RefreshToken, ExpiresAt: time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)}
	}
	return c
}

// Serialize rotation with the daemon's link and unlink handlers. Readers
// continue using the last complete file while GitHub responds.
var linkMu sync.Mutex

// Refresh renews a device link if due. A changed runner token requires a
// daemon restart because the runner clients hold their token in memory.
func Refresh(ctx context.Context, instance, tokenFile string) (renewed, runnerChanged bool, err error) {
	linkMu.Lock()
	defer linkMu.Unlock()
	l, err := Load(instance)
	if err != nil || l == nil || l.Via != ViaDevice || l.RefreshToken == "" {
		return false, false, err
	}
	if !l.ExpiresAt.IsZero() && time.Until(l.ExpiresAt) <= 10*time.Minute {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		r, err := post(ctx, "/login/oauth/access_token", url.Values{
			"client_id": {l.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {l.RefreshToken},
		})
		if err != nil {
			return false, false, errors.New("GitHub token renewal failed")
		}
		if r.Error == "bad_refresh_token" {
			return false, false, errors.New("GitHub refresh token rejected: sign in again")
		}
		if r.Error != "" || r.AccessToken == "" || r.RefreshToken == "" || r.ExpiresIn <= 0 {
			return false, false, errors.New("GitHub did not return a renewed token pair")
		}
		// Setup may have copied this same token to the runner file. Keep
		// only its digest so a failed second write can be retried after restart.
		if token, err := gh.Token(tokenFile); err == nil && token == l.Token {
			l.PreviousTokenHash = tokenHash(token)
		}
		l.Token = r.AccessToken
		l.RefreshToken = r.RefreshToken
		l.ExpiresAt = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)
		if err := save(instance, *l); err != nil {
			return false, false, err
		}
		renewed = true
	}
	if l.PreviousTokenHash != "" {
		token, err := gh.Token(tokenFile)
		if err != nil {
			return renewed, false, err
		}
		if tokenHash(token) == l.PreviousTokenHash && token != l.Token {
			if err := writePrivate(tokenFile, []byte(l.Token)); err != nil {
				return renewed, false, err
			}
			runnerChanged = true
		}
	}
	return renewed, runnerChanged, nil
}

func tokenHash(token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
}
