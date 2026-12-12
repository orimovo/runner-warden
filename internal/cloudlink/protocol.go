package cloudlink

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/orimovo/runner-warden/internal/console"
	"github.com/orimovo/runner-warden/internal/core"
)

// Agent API paths, relative to the server. See docs/cloud-protocol.md.
const (
	PathEnrol    = "/agent/v1/enrol"
	PathReport   = "/agent/v1/report"
	PathCommands = "/agent/v1/commands"
	PathResults  = "/agent/v1/results"
	PathProgress = "/agent/v1/progress"
	PathUnlink   = "/agent/v1/unlink"
)

// Request headers on every call after enrolment.
const (
	HeaderHost      = "X-RW-Host"
	HeaderTime      = "X-RW-Time"
	HeaderSignature = "X-RW-Signature"
)

// EnrolRequest trades a one-time code for a host token.
type EnrolRequest struct {
	Code     string `json:"code"`
	Name     string `json:"name"`     // the instance, as the dashboard shows it
	Hostname string `json:"hostname"` // the machine
	Version  string `json:"version"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	// Previous is the link this host had with the same service, sent when
	// it links again: the service then keeps the host's record (its id,
	// history and charts) in place of adding a second one.
	Previous *PreviousLink `json:"previous,omitempty"`
}

// PreviousLink proves which host record a re-link continues: its id and
// the token it was given.
type PreviousLink struct {
	HostID string `json:"host_id"`
	Token  string `json:"token"`
}

// EnrolResponse is the new host's identity.
type EnrolResponse struct {
	HostID        string `json:"host_id"`
	Workspace     string `json:"workspace"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	Token         string `json:"token"`
	Key           string `json:"key"` // hex, 32 bytes or more: signs requests and commands
}

// Report is what the host sends on each interval.
type Report struct {
	GitHubLogin  string          `json:"github_login,omitempty"`
	ConfigEditor *ConfigEditor   `json:"config_editor,omitempty"`
	AutoUpdate   string          `json:"auto_update,omitempty"`
	SentAt       time.Time       `json:"sent_at"`
	Version      string          `json:"version"`
	Actions      string          `json:"actions"`  // the host's cap
	Terminal     bool            `json:"terminal"` // effective permission for terminal.run
	Status       json.RawMessage `json:"status"`   // GET /v1/status, as is
	// Cleanup is the latest dry-run plan, sent when it is new.
	Cleanup   []core.CleanupHost `json:"cleanup,omitempty"`
	CleanupAt time.Time          `json:"cleanup_at,omitzero"`
	// JobLog is the tail of the job the service asked for (log_job), sent
	// only while cloud.job_logs is on.
	JobLog *JobLog `json:"job_log,omitempty"`
}

// ConfigEditor identifies a specific synchronized revision. Never send
// the raw config, local paths or credentials to Cloud.
type ConfigEditor struct {
	Source string            `json:"source"`
	Commit string            `json:"commit"`
	Values map[string]string `json:"values"`
}

// JobLog is a job's console output as far as its host has it: one section
// per step, oldest first, the runner's secret masking applied, capped at
// console.MaxLines lines. Off says the host has cloud.job_logs off.
type JobLog struct {
	JobID    string            `json:"job_id"`
	At       time.Time         `json:"at"`
	Off      bool              `json:"off,omitempty"`
	Error    string            `json:"error,omitempty"`
	Sections []console.Section `json:"sections,omitempty"`
}

// ReportResponse tells the agent how often to report.
type ReportResponse struct {
	IntervalSeconds int  `json:"interval_seconds,omitempty"`
	Watching        bool `json:"watching,omitempty"` // someone has the host open
	// LogJob is the job id someone has open: send its console output in the
	// next reports while it is set.
	LogJob string `json:"log_job,omitempty"`
}

// Command is one signed request from the dashboard.
type Command struct {
	ID        string `json:"id"`
	HostID    string `json:"host_id"`
	Action    string `json:"action"`
	Args      string `json:"args,omitempty"`  // a JSON object, as text: signed as sent
	Actor     string `json:"actor,omitempty"` // who asked, for the log
	IssuedAt  int64  `json:"issued_at"`       // unix seconds
	ExpiresAt int64  `json:"expires_at"`
	Signature string `json:"signature"` // hex HMAC-SHA256 of SignedBytes
}

// CommandsResponse is a long poll's answer.
type CommandsResponse struct {
	Commands []Command `json:"commands"`
	// Report asks for a report now: someone opened a page and the last
	// report is old. Sent only to agents that poll with report=1.
	Report bool `json:"report,omitempty"`
}

// JobStep is one step of a running job, from GitHub, added to a watched
// report's status under job_steps, keyed by job id.
type JobStep struct {
	Number      int64     `json:"number"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`               // queued, in_progress, completed
	Conclusion  string    `json:"conclusion,omitempty"` // once completed
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
}

// Progress carries a cleanup snapshot or the short-lived GitHub prompt.
// The device secret and OAuth token never leave the host.
type Progress struct {
	CommandID  string         `json:"command_id"`
	UserCode   string         `json:"user_code,omitempty"`
	ExpiresIn  int            `json:"expires_in,omitempty"` // seconds
	Done       int            `json:"done"`                 // steps finished
	Total      int            `json:"total"`                // steps in all
	Bytes      int64          `json:"bytes"`                // the plan's size of the finished steps
	TotalBytes int64          `json:"total_bytes"`          // the plan's size of every step, as far as known
	Freed      int64          `json:"freed"`                // measured so far
	Current    string         `json:"current,omitempty"`    // the step running now ("host/id")
	Label      string         `json:"label,omitempty"`
	Lines      []string       `json:"lines,omitempty"` // the current step's commands so far
	Steps      []ProgressStep `json:"steps,omitempty"` // finished steps, in order
}

// ProgressStep is one finished step of a running command.
type ProgressStep struct {
	Item  string   `json:"item"`
	Label string   `json:"label,omitempty"`
	Freed int64    `json:"freed,omitempty"`
	Kept  []string `json:"kept,omitempty"`
	Error string   `json:"error,omitempty"`
	Lines []string `json:"lines,omitempty"` // the commands it ran
}

// Result is a command's outcome.
type Result struct {
	CommandID string `json:"command_id"`
	OK        bool   `json:"ok"`
	// Refused is set when the host would not run it (cap, expiry,
	// signature, unknown item): nothing was changed.
	Refused bool   `json:"refused,omitempty"`
	Error   string `json:"error,omitempty"`
	Output  any    `json:"output,omitempty"`
}

// SignedBytes is what the service signs for a command.
func (c *Command) SignedBytes() []byte {
	sum := sha256.Sum256([]byte(c.Args))
	return []byte("rw-cmd-v1\n" + c.ID + "\n" + c.HostID + "\n" + c.Action + "\n" +
		strconv.FormatInt(c.IssuedAt, 10) + "\n" + strconv.FormatInt(c.ExpiresAt, 10) + "\n" + hex.EncodeToString(sum[:]))
}

// Sign signs the command with the host's key (the service and tests).
func (c *Command) Sign(key string) { c.Signature = Sign(key, c.SignedBytes()) }

// Sign is the hex HMAC-SHA256 of msg under key, the key's hex text taken as
// bytes as it is (as kscript's ->hmac(key) does).
func Sign(key string, msg []byte) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write(msg)
	return hex.EncodeToString(m.Sum(nil))
}

// MaxCommandLife is the longest a command may live: one that sat longer
// (the host was offline) is never run.
const MaxCommandLife = 2 * time.Minute

// clockSkew is how far ahead of the host's clock a command may be issued.
const clockSkew = time.Minute

// verify checks a command's signature, target and lifetime.
func (c *Command) verify(key, hostID string, now time.Time) error {
	if !hmac.Equal([]byte(c.Signature), []byte(Sign(key, c.SignedBytes()))) {
		return fmt.Errorf("bad signature")
	}
	if c.HostID != hostID {
		return fmt.Errorf("command is for another host")
	}
	issued, expires := time.Unix(c.IssuedAt, 0), time.Unix(c.ExpiresAt, 0)
	switch {
	case expires.Sub(issued) > MaxCommandLife || !expires.After(issued):
		return fmt.Errorf("command lifetime over %s", MaxCommandLife)
	case now.After(expires):
		return fmt.Errorf("command expired %s ago", now.Sub(expires).Round(time.Second))
	case issued.After(now.Add(clockSkew)):
		return fmt.Errorf("command issued in the future: check this host's clock")
	}
	return nil
}

// RequestSigningBytes is what the host signs on each call, so a token alone
// is not enough to act as the host.
func RequestSigningBytes(method, path string, unix int64, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte("rw-req-v1\n" + method + "\n" + path + "\n" + strconv.FormatInt(unix, 10) + "\n" + hex.EncodeToString(sum[:]))
}
