package hookapi

import (
	"context"
	"net/http"

	"github.com/orimovo/runner-warden/internal/cloudlink"
)

// PathCloudLink links the instance to runner-warden Cloud with a code from
// the dashboard, unlinks it (Off), or with neither describes the link
// (POST CloudLinkRequest). The service keeps the link: its file is root's.
const PathCloudLink = "/v1/cloud/link"

// CloudLinkRequest is a code to link with, or Off.
type CloudLinkRequest struct {
	Code   string `json:"code,omitempty"`
	Server string `json:"server,omitempty"` // "" for runner-warden Cloud
	Name   string `json:"name,omitempty"`   // "" for the instance name
	Off    bool   `json:"off,omitempty"`
}

// CloudLinkResponse is the link as it stands.
type CloudLinkResponse struct {
	Link  cloudlink.Info `json:"link"`
	Error string         `json:"error,omitempty"`
}

func (h Handlers) registerCloud(mux *http.ServeMux) {
	mux.HandleFunc("POST "+PathCloudLink, func(w http.ResponseWriter, r *http.Request) {
		var req CloudLinkRequest
		if !decode(w, r, &req) {
			return
		}
		if h.CloudLink == nil {
			http.Error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		reply(w, h.CloudLink(r.Context(), req), nil)
	})
}

// CloudLink links, unlinks or describes the instance's Cloud link.
func (c *Client) CloudLink(ctx context.Context, req CloudLinkRequest) (CloudLinkResponse, error) {
	var r CloudLinkResponse
	err := c.do(ctx, http.MethodPost, PathCloudLink, req, &r)
	return r, err
}
