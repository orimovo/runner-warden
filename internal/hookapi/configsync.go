package hookapi

import (
	"context"
	"net/http"

	"github.com/orimovo/runner-warden/internal/configsync"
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
