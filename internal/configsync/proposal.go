package configsync

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"

	"github.com/orimovo/runner-warden/internal/config"
	gh "github.com/orimovo/runner-warden/internal/github"
)

// Proposal describes changes to a specific synced revision of [limits] and [cloud].
type Proposal struct {
	Commit  string            `json:"commit"`
	Source  string            `json:"source"`
	Changes map[string]string `json:"changes"`
}

type proposalClient interface {
	BranchSHA(context.Context, string, string, string) (string, error)
	DraftFilePR(context.Context, string, string, string, string, string, string, string, gh.FileChange) (gh.PR, error)
}

var (
	fullSHA       = regexp.MustCompile("^[0-9a-f]{40}$")
	sizeValue     = regexp.MustCompile("^[1-9][0-9]*(MiB|GiB)$")
	countValue    = regexp.MustCompile("^(0|[1-9][0-9]{0,4})$")
	errChanged    = errors.New("config source or commit changed")
	errInvalid    = errors.New("invalid config changes")
	errValidation = errors.New("config validation failed")
)

// Propose opens a draft against the linked branch without applying anything.
// Only fixed errors cross the host boundary, including on validation failure.
func (s *Syncer) Propose(ctx context.Context, p Proposal) (gh.PR, error) {
	s.check.Lock()
	defer s.check.Unlock()
	src, err := LoadSource(s.o.Instance)
	if err != nil || src == nil {
		return gh.PR{}, errors.New("config source unavailable")
	}
	st := s.Status()
	if p.Source != src.String() || src.Repo != st.Repo || src.Path != st.Path || src.Ref != st.Ref ||
		!fullSHA.MatchString(p.Commit) || p.Commit != st.Commit || st.Pending != "" {
		return gh.PR{}, errChanged
	}
	if len(p.Changes) == 0 || !applyProposal(&config.Config{}, p.Changes) {
		return gh.PR{}, errInvalid
	}
	c, err := s.client(*src)
	if err != nil {
		return gh.PR{}, proposalError(err)
	}
	writer, ok := c.(proposalClient)
	if !ok {
		return gh.PR{}, errors.New("config source unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	owner, repo := src.Owner(), src.Name()
	tip, err := writer.BranchSHA(ctx, owner, repo, src.Ref)
	if errors.Is(err, gh.ErrNotFound) {
		return gh.PR{}, errors.New("config source must be a branch")
	}
	if err != nil {
		return gh.PR{}, proposalError(err)
	}
	if tip != p.Commit {
		return gh.PR{}, errChanged
	}
	data, _, err := c.GetFile(ctx, owner, repo, src.Path, tip)
	if err != nil {
		return gh.PR{}, proposalError(err)
	}
	want, err := Validate(data, s.o.Current, s.o.Instance)
	if err != nil {
		return gh.PR{}, errValidation
	}
	before, cloud := want.Limits, want.Cloud
	applyProposal(want, p.Changes)
	if (cloud.Actions != want.Cloud.Actions || cloud.Terminal != want.Cloud.Terminal) && want.Cloud.Terminal && want.CloudActions() != config.CloudAll {
		return gh.PR{}, errInvalid
	}
	if want.Limits == before && cloud == want.Cloud {
		return gh.PR{}, errors.New("no config changes")
	}
	edited := editProposal(string(data), p.Changes)
	// Verify the entire interpreted file. A lookalike key in a multiline
	// string or another table must never be changed by the text edit.
	got, err := Validate(edited, s.o.Current, s.o.Instance)
	if err != nil || !reflect.DeepEqual(got, want) {
		return gh.PR{}, errValidation
	}
	pr, err := writer.DraftFilePR(ctx, owner, repo, "runner-warden/config-"+rand.Text(), src.Ref, tip,
		"Update Runner Warden configuration", "Review the proposed settings and any changes to Cloud permissions before merging. The host will pick up merged changes through normal config sync.",
		gh.FileChange{Path: src.Path, Content: edited})
	if err != nil {
		return gh.PR{}, proposalError(err)
	}
	return pr, nil
}

func proposalError(err error) error {
	if errors.Is(err, gh.ErrBaseChanged) {
		return errChanged
	}
	var api *github.ErrorResponse
	if errors.As(err, &api) && api.Response != nil && api.Response.StatusCode == http.StatusUnauthorized {
		return errors.New("GitHub authentication failed (401)")
	}
	return errors.New("GitHub request failed")
}

func applyProposal(cfg *config.Config, changes map[string]string) bool {
	l := &cfg.Limits
	for k, v := range changes {
		switch k {
		case "cloud_actions":
			if v != config.CloudSafe && v != config.CloudReadOnly && v != config.CloudAll {
				return false
			}
			cfg.Cloud.Actions = v
		case "terminal", "job_logs":
			if v != "true" && v != "false" {
				return false
			}
			if k == "terminal" {
				cfg.Cloud.Terminal = v == "true"
			} else {
				cfg.Cloud.JobLogs = v == "true"
			}
		case "memory_budget", "default_job_mem":
			var size config.Size
			if !sizeValue.MatchString(v) || size.UnmarshalText([]byte(v)) != nil || size <= 0 {
				return false
			}
			if k == "memory_budget" {
				l.MemoryBudget = size
			} else {
				l.DefaultJobMem = size
			}
		case "max_runners", "lanes", "max_parked":
			if !countValue.MatchString(v) {
				return false
			}
			n, _ := strconv.Atoi(v)
			if n > 10000 || (k != "max_runners" && n == 0) || (k == "lanes" && n > 100) {
				return false
			}
			switch k {
			case "max_runners":
				l.MaxRunners = n
			case "lanes":
				l.Lanes = n
			case "max_parked":
				l.MaxParked = n
			}
		default:
			return false
		}
	}
	return true
}

var (
	limitsHeader = regexp.MustCompile(`^[ \t]*\[[ \t]*["']?limits["']?[ \t]*\][ \t]*(#.*)?\r?$`)
	cloudHeader  = regexp.MustCompile(`^[ \t]*\[[ \t]*["']?cloud["']?[ \t]*\][ \t]*(#.*)?\r?$`)
	scalarLine   = regexp.MustCompile(`^([ \t]*["']?([a-z_]+)["']?[ \t]*=[ \t]*)([^#\r\n]*?)([ \t]*(#.*)?\r?)$`)
)

func editProposal(data string, changes map[string]string) []byte {
	limits, cloud := map[string]string{}, map[string]string{}
	for k, v := range changes {
		switch k {
		case "cloud_actions":
			cloud["actions"] = strconv.Quote(v)
		case "job_logs", "terminal":
			cloud[k] = v
		case "memory_budget", "default_job_mem":
			limits[k] = strconv.Quote(v)
		default:
			limits[k] = v
		}
	}
	lines := strings.Split(data, "\n")
	if len(limits) > 0 {
		header := slices.IndexFunc(lines, limitsHeader.MatchString)
		if header < 0 {
			return nil
		}
		editTable(lines, header, limits)
	}
	if len(cloud) > 0 {
		header := slices.IndexFunc(lines, cloudHeader.MatchString)
		if header < 0 {
			suffix := ""
			if strings.Contains(data, "\r\n") {
				suffix = "\r"
			}
			lines[len(lines)-1] += suffix
			header = len(lines)
			lines = append(lines, "[cloud]"+suffix, "")
		}
		editTable(lines, header, cloud)
	}
	return []byte(strings.Join(lines, "\n"))
}

// Replace scalar values in place and insert missing keys after the header.
func editTable(lines []string, header int, values map[string]string) {
	for i := header + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			break
		}
		if m := scalarLine.FindStringSubmatch(lines[i]); m != nil {
			if v, ok := values[m[2]]; ok {
				lines[i] = m[1] + v + m[4]
				delete(values, m[2])
			}
		}
	}
	suffix := ""
	if strings.HasSuffix(lines[header], "\r") {
		suffix = "\r"
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		lines[header] += "\n" + key + " = " + values[key] + suffix
	}
}
