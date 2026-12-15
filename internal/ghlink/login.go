package ghlink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// GitHubURL is where the device flow runs; tests point it elsewhere.
var GitHubURL = "https://github.com"

// ErrDenied means the person declined the sign-in at GitHub.
var ErrDenied = errors.New("the sign-in was declined at GitHub")

var errExpired = errors.New("the sign-in code expired: try again")

// clientID is the build's client ID, or the environment's.
func clientID() string {
	if v := strings.TrimSpace(os.Getenv("RUNNER_WARDEN_GITHUB_CLIENT_ID")); v != "" {
		return v
	}
	return ClientID
}

// HasOwnSignIn reports whether this build can sign in by itself (device
// flow) rather than through the GitHub CLI.
func HasOwnSignIn() bool { return clientID() != "" }

// DeviceCode is what the person enters at GitHub.
type DeviceCode struct {
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	deviceCode      string
}

type deviceResp struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	RefreshToken    string `json:"refresh_token"`
	AccessToken     string `json:"access_token"`
	Scope           string `json:"scope"`
	Error           string `json:"error"`
	ErrorDesc       string `json:"error_description"`
}

func post(ctx context.Context, path string, form url.Values) (deviceResp, error) {
	var r deviceResp
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, GitHubURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return r, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return r, err
	}
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("%s: %s", path, resp.Status)
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// StartDevice asks GitHub for a code for the person to enter, for scopes
// (nil: Scopes).
func StartDevice(ctx context.Context, scopes []string) (DeviceCode, error) {
	if scopes == nil {
		scopes = Scopes
	}
	id := clientID()
	if id == "" {
		return DeviceCode{}, errors.New("this build has no GitHub sign-in of its own")
	}
	r, err := post(ctx, "/login/device/code", url.Values{"client_id": {id}, "scope": {strings.Join(scopes, " ")}})
	if err != nil {
		return DeviceCode{}, fmt.Errorf("start GitHub sign-in: %w", err)
	}
	if r.Error != "" {
		return DeviceCode{}, fmt.Errorf("start GitHub sign-in: %s %s", r.Error, r.ErrorDesc)
	}
	if r.Interval <= 0 {
		r.Interval = 5
	}
	return DeviceCode{UserCode: r.UserCode, VerificationURI: r.VerificationURI, ExpiresIn: r.ExpiresIn, Interval: r.Interval, deviceCode: r.DeviceCode}, nil
}

// DeviceLogin obtains a token locally. Only the user code and its lifetime
// are shown remotely. Keep provider errors out of command history and logs.
func DeviceLogin(ctx context.Context, prompt func(userCode string, expiresIn int) error) (Credentials, error) {
	dc, err := StartDevice(ctx, nil)
	if err != nil || dc.deviceCode == "" || dc.UserCode == "" || dc.ExpiresIn <= 0 {
		return Credentials{}, errors.New("could not start GitHub device sign-in")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(dc.ExpiresIn)*time.Second)
	defer cancel()
	if err := prompt(dc.UserCode, dc.ExpiresIn); err != nil {
		return Credentials{}, errors.New("could not send the GitHub verification code to Cloud")
	}
	token, err := WaitDevice(ctx, dc)
	switch {
	case err == nil, errors.Is(err, ErrDenied), errors.Is(err, context.Canceled):
		return token, err
	case errors.Is(err, errExpired), errors.Is(err, context.DeadlineExceeded):
		return Credentials{}, errExpired
	default:
		return Credentials{}, errors.New("GitHub device sign-in failed")
	}
}

// WaitDevice polls until the person has entered the code (or declined, or
// it expired) and returns the token.
func WaitDevice(ctx context.Context, dc DeviceCode) (Credentials, error) {
	interval := time.Duration(dc.Interval) * time.Second
	deadline := time.Now().Add(time.Duration(max(dc.ExpiresIn, 60)) * time.Second)
	for {
		select {
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		case <-time.After(interval):
		}
		if time.Now().After(deadline) {
			return Credentials{}, errExpired
		}
		r, err := post(ctx, "/login/oauth/access_token", url.Values{
			"client_id":   {clientID()},
			"device_code": {dc.deviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		})
		if err != nil {
			continue // a network blip: keep polling until the code expires
		}
		switch r.Error {
		case "":
			if r.AccessToken == "" {
				return Credentials{}, errors.New("GitHub sent no token")
			}
			return r.credentials(), nil
		case "authorization_pending":
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			return Credentials{}, ErrDenied
		case "expired_token":
			return Credentials{}, errExpired
		default:
			return Credentials{}, fmt.Errorf("GitHub sign-in: %s %s", r.Error, r.ErrorDesc)
		}
	}
}

// GHLogin is the fallback sign-in: the GitHub CLI's token, after gh adds
// any scope the link needs (gh asks the person in the browser). sudoUser,
// when set, runs gh as that user (the person behind sudo).
func GHLogin(ctx context.Context, sudoUser string, scopes []string, haveScopes func(token string) ([]string, error)) (string, error) {
	if scopes == nil {
		scopes = Scopes
	}
	gh := func(args ...string) *exec.Cmd {
		if sudoUser != "" {
			return exec.CommandContext(ctx, "sudo", append([]string{"-u", sudoUser, "-H", "gh"}, args...)...) //nolint:gosec // fixed args; the caller passes SUDO_USER only when root
		}
		return exec.CommandContext(ctx, "gh", args...) //nolint:gosec // gh with fixed subcommands
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return "", errors.New("signing in needs the GitHub CLI in this build: install gh (https://cli.github.com), or update runner-warden")
	}
	token := func() string {
		b, err := gh("auth", "token").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	interactive := func(args ...string) error {
		c := gh(args...)
		c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stderr, os.Stderr
		return c.Run()
	}
	t := token()
	if t == "" {
		if err := interactive("auth", "login", "-h", "github.com", "-s", strings.Join(scopes, ",")); err != nil {
			return "", fmt.Errorf("gh auth login: %w", err)
		}
		t = token()
	}
	if t == "" {
		return "", errors.New("gh has no token")
	}
	if haveScopes != nil {
		have, err := haveScopes(t)
		if err != nil {
			return "", err
		}
		if missing := MissingOf(have, scopes); len(missing) > 0 {
			if err := interactive("auth", "refresh", "-h", "github.com", "-s", strings.Join(missing, ",")); err != nil {
				return "", fmt.Errorf("gh auth refresh: %w", err)
			}
			t = token()
		}
	}
	return t, nil
}

// Missing lists the scopes in Scopes that have lacks. A token that reports
// no scopes (fine-grained) lacks none we can tell.
func Missing(have []string) []string { return MissingOf(have, Scopes) }

// MissingOf lists the scopes in want that have lacks.
func MissingOf(have, want []string) []string {
	if slices.Contains(have, "unknown") {
		return nil
	}
	var out []string
	for _, s := range want {
		if !slices.Contains(have, s) {
			out = append(out, s)
		}
	}
	return out
}
