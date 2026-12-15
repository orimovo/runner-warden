package hookapi

import (
	"context"
	"net/http"

	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/ghlink"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// Config sync endpoints.
const (
	// PathConfigSync checks the linked config file now (POST
	// configsync.SyncRequest) and answers with configsync.Status.
	PathConfigSync = "/v1/config/sync"
	// PathConfigSource links, previews or unlinks the config file in
	// GitHub (POST configsync.LinkRequest).
	PathConfigSource = "/v1/config/source"
)

func (h Handlers) registerConfig(mux *http.ServeMux) {
	h.registerGitHubLink(mux)
	mux.HandleFunc("POST "+PathConfigSync, func(w http.ResponseWriter, r *http.Request) {
		var req configsync.SyncRequest
		if !decode(w, r, &req) {
			return
		}
		if h.ConfigSync == nil {
			http.Error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		reply(w, h.ConfigSync(r.Context(), req), nil)
	})
	mux.HandleFunc("POST "+PathConfigSource, func(w http.ResponseWriter, r *http.Request) {
		var req configsync.LinkRequest
		if !decode(w, r, &req) {
			return
		}
		if h.ConfigSource == nil {
			http.Error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		reply(w, h.ConfigSource(r.Context(), req), nil)
	})
}

// ConfigSync asks the service to check its linked config file now.
func (c *Client) ConfigSync(ctx context.Context, req configsync.SyncRequest) (configsync.Status, error) {
	var r configsync.Status
	err := c.do(ctx, http.MethodPost, PathConfigSync, req, &r)
	return r, err
}

// ConfigSource links, previews or unlinks the instance's config file in
// GitHub.
func (c *Client) ConfigSource(ctx context.Context, req configsync.LinkRequest) (configsync.LinkResponse, error) {
	var r configsync.LinkResponse
	err := c.do(ctx, http.MethodPost, PathConfigSource, req, &r)
	return r, err
}

// PathGitHubLink stores or removes the instance's GitHub link (POST
// GitHubLinkRequest): the CLI signs in as the person, the service (root)
// keeps the token.
const PathGitHubLink = "/v1/github/link"

// GitHubLinkRequest carries a sign-in to store, or Off to remove it.
type GitHubLinkRequest struct {
	ghlink.Renewal
	Token string `json:"token,omitempty"`
	Via   string `json:"via,omitempty"`
	Off   bool   `json:"off,omitempty"`
}

// GitHubLinkResponse is the stored link, and the scopes it lacks.
type GitHubLinkResponse struct {
	Link    ghlink.Info `json:"link"`
	Missing []string    `json:"missing,omitempty"`
	Error   string      `json:"error,omitempty"`
}

func (h Handlers) registerGitHubLink(mux *http.ServeMux) {
	mux.HandleFunc("POST "+PathGitHubLink, func(w http.ResponseWriter, r *http.Request) {
		var req GitHubLinkRequest
		if !decode(w, r, &req) {
			return
		}
		if h.GitHubLink == nil {
			http.Error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		reply(w, h.GitHubLink(r.Context(), req), nil)
	})
	mux.HandleFunc("POST "+PathGitHubBrowse, func(w http.ResponseWriter, r *http.Request) {
		var req GitHubBrowseRequest
		if !decode(w, r, &req) {
			return
		}
		if h.GitHubBrowse == nil {
			http.Error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		reply(w, h.GitHubBrowse(r.Context(), req), nil)
	})
}

// GitHubLink stores (or removes) the instance's GitHub link.
func (c *Client) GitHubLink(ctx context.Context, req GitHubLinkRequest) (GitHubLinkResponse, error) {
	var r GitHubLinkResponse
	err := c.do(ctx, http.MethodPost, PathGitHubLink, req, &r)
	return r, err
}

// PathGitHubBrowse lists what the GitHub link can see, for the wizard
// (POST GitHubBrowseRequest): the token never leaves the service.
const PathGitHubBrowse = "/v1/github/browse"

// GitHubBrowseRequest asks for one list: "repos", "files" (Suffix files in
// Repo at Ref), "images" or "tags" (of Image).
type GitHubBrowseRequest struct {
	What   string     `json:"what"`
	Repo   string     `json:"repo,omitempty"`
	Ref    string     `json:"ref,omitempty"`
	Suffix string     `json:"suffix,omitempty"`
	Image  gh.Package `json:"image,omitzero"`
}

// GitHubBrowseResponse holds the list asked for.
type GitHubBrowseResponse struct {
	Repos  []gh.Repo    `json:"repos,omitempty"`
	Files  []string     `json:"files,omitempty"`
	Images []gh.Package `json:"images,omitempty"`
	Tags   []string     `json:"tags,omitempty"`
	Error  string       `json:"error,omitempty"`
}

// GitHubBrowse lists repos, files, images or tags with the GitHub link.
func (c *Client) GitHubBrowse(ctx context.Context, req GitHubBrowseRequest) (GitHubBrowseResponse, error) {
	var r GitHubBrowseResponse
	err := c.do(ctx, http.MethodPost, PathGitHubBrowse, req, &r)
	return r, err
}
