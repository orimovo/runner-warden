package configsync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// Results a check can end with.
const (
	ResultOff        = "off"         // no link: config.toml is managed by hand
	ResultInSync     = "in-sync"     // the live config is the file at Commit
	ResultApplied    = "applied"     // a new version was written; no restart was needed
	ResultRestarting = "restarting"  // a new version was written; the service restarts in place to use it
	ResultRejected   = "rejected"    // the file at Rejected failed validation; the live config is unchanged
	ResultRolledBack = "rolled-back" // the service could not start with Rejected; the last good config is back
	ResultError      = "error"       // GitHub could not be reached or read; the live config is unchanged
)

// Status is what the last check found. It is kept in StatePath, so it
// survives restarts and the rollback on a failed start can read it.
type Status struct {
	Result   string `json:"result"`
	Repo     string `json:"repo,omitempty"`
	Path     string `json:"path,omitempty"`
	Ref      string `json:"ref,omitempty"`
	Interval string `json:"interval,omitempty"`
	// Commit is the commit the live config came from ("" until the first
	// version is applied or found already in place).
	Commit    string    `json:"commit,omitempty"`
	AppliedAt time.Time `json:"applied_at,omitzero"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// Pending is a commit written to config.toml whose first start has not
	// finished yet; Attempts counts starts tried with it.
	Pending  string `json:"pending,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	// Rejected is a commit that will not be tried again until the file
	// changes in GitHub; Error says why.
	Rejected string    `json:"rejected,omitempty"`
	Error    string    `json:"error,omitempty"`
	ErrorAt  time.Time `json:"error_at,omitzero"`
	// LocalEdit is set when the last apply replaced a hand edit of
	// config.toml.
	LocalEdit bool `json:"local_edit,omitempty"`
}

// Linked reports whether a source is set.
func (s Status) Linked() bool { return s.Repo != "" }

// Summary is one line for status and logs.
func (s Status) Summary() string {
	if !s.Linked() {
		return "managed on this host (not linked to GitHub)"
	}
	src := s.Repo + "/" + s.Path + "@" + s.Ref
	at := ""
	if !s.CheckedAt.IsZero() {
		at = ", checked " + ago(s.CheckedAt)
	}
	switch s.Result {
	case ResultInSync, ResultApplied:
		return fmt.Sprintf("%s · in sync at %s%s", src, Short(s.Commit), at)
	case ResultRestarting:
		return fmt.Sprintf("%s · applying %s (restarting in place)", src, Short(s.Pending))
	case ResultRejected:
		return fmt.Sprintf("%s · REJECTED %s: %s (running %s)", src, Short(s.Rejected), s.Error, orNone(Short(s.Commit)))
	case ResultRolledBack:
		return fmt.Sprintf("%s · ROLLED BACK %s: %s (running the last good config)", src, Short(s.Rejected), s.Error)
	case ResultError:
		return fmt.Sprintf("%s · CHECK FAILED: %s (running %s%s)", src, s.Error, orNone(Short(s.Commit)), at)
	}
	return src + " · not checked yet"
}

func orNone(s string) string {
	if s == "" {
		return "the local config"
	}
	return s
}

// Short is a commit's short form.
func Short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func ago(t time.Time) string {
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh ago", int(d.Hours()))
}

// LoadStatus reads the saved status; a missing file is a zero Status.
func LoadStatus(instance string) (Status, error) {
	var s Status
	b, err := os.ReadFile(StatePath(instance))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return Status{}, fmt.Errorf("%s: %w", StatePath(instance), err)
	}
	return s, nil
}

// SaveStatus writes the status atomically.
func SaveStatus(instance string, s Status) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(StatePath(instance), append(b, '\n'), 0o640, -1)
}
