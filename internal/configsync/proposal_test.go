package configsync

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"

	gh "github.com/orimovo/runner-warden/internal/github"
)

const proposalTip = "1234567890123456789012345678901234567890"

func proposalSetup(t *testing.T, handler http.HandlerFunc) (*env, Proposal) {
	t.Helper()
	e := setup(t)
	e.link(t)
	e.gh.set(proposalTip, "ci/config.toml", read(t, e.live))
	if st := e.s.Check(t.Context()); st.Commit != proposalTip {
		t.Fatal(st)
	}
	e.s.o.LinkToken = func() string { return "linked" }
	e.s.o.NewGitHub = func(token string) (GitHub, error) {
		if token != "linked" {
			t.Fatal("wrong credentials")
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		u := server.URL + "/"
		return gh.NewREST(token, github.WithURLs(&u, &u))
	}
	return e, Proposal{Commit: proposalTip, Source: "acme/infra/ci/config.toml@main", Changes: map[string]string{"lanes": "5"}}
}

func TestProposeDraft(t *testing.T) {
	var data, want, branch string
	e, p := proposalSetup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer linked" {
			t.Error("missing linked credentials")
		}
		var payload struct {
			Parents              []string
			Ref, SHA, Head, Base string
			Draft                bool
		}
		write := func(s string) { _, _ = w.Write([]byte(s)) }
		decode := func(v any) {
			if err := json.NewDecoder(r.Body).Decode(v); err != nil {
				t.Error(err)
			}
		}
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/acme/infra/") {
		case "GET git/ref/heads/main":
			write(`{"object":{"sha":"` + proposalTip + `"}}`)
		case "GET contents/ci/config.toml":
			if r.URL.Query().Get("ref") != proposalTip {
				t.Error("file was not pinned")
			}
			write(`{"type":"file","encoding":"base64","content":"` + base64.StdEncoding.EncodeToString([]byte(data)) + `"}`)
		case "GET git/commits/" + proposalTip:
			write(`{"tree":{"sha":"original"}}`)
		case "POST git/trees":
			var tree struct {
				BaseTree string `json:"base_tree"`
				Tree     []struct{ Path, Content string }
			}
			decode(&tree)
			if tree.BaseTree != "original" || len(tree.Tree) != 1 || tree.Tree[0].Path != "ci/config.toml" || tree.Tree[0].Content != want {
				t.Errorf("unexpected tree %#v", tree)
			}
			write(`{"sha":"edited"}`)
		case "POST git/commits":
			decode(&payload)
			if len(payload.Parents) != 1 || payload.Parents[0] != proposalTip {
				t.Error("unexpected parent")
			}
			write(`{"sha":"proposed"}`)
		case "POST git/refs":
			decode(&payload)
			if !strings.HasPrefix(payload.Ref, "refs/heads/runner-warden/config-") || payload.SHA != "proposed" {
				t.Error("wrong ref")
			}
			branch = strings.TrimPrefix(payload.Ref, "refs/heads/")
			write("{}")
		case "POST pulls":
			decode(&payload)
			if !payload.Draft || payload.Base != "main" || payload.Head != branch || branch == "" {
				t.Error("expected a draft from the new branch")
			}
			write(`{"number":42,"html_url":"https://github.com/acme/infra/pull/42"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(500)
		}
	})
	live := read(t, e.live)
	status := e.s.Status()
	data = strings.Replace(live, `memory_budget = "22GiB"`, "  memory_budget = '22GiB'  # keep\nmax_runners=3", 1)
	want = strings.Replace(data, "[limits]\n  memory_budget = '22GiB'  # keep\nmax_runners=3", "[limits]\ndefault_job_mem = \"512MiB\"\nlanes = 100\nmax_parked = 10000\n  memory_budget = \"24GiB\"  # keep\nmax_runners=0", 1)
	data += "\n[cloud]\nactions = \"safe\" # keep\nterminal = false\n"
	want += "\n[cloud]\njob_logs = true\nactions = \"all\" # keep\nterminal = true\n"
	data = strings.ReplaceAll(data, "\n", "\r\n")
	want = strings.ReplaceAll(want, "\n", "\r\n")
	p.Changes = map[string]string{"cloud_actions": "all", "terminal": "true", "job_logs": "true", "memory_budget": "24GiB", "lanes": "100", "max_parked": "10000", "max_runners": "0", "default_job_mem": "512MiB"}
	pr, err := e.s.Propose(t.Context(), p)
	if err != nil || !pr.Created || pr.Number != 42 || pr.URL != "https://github.com/acme/infra/pull/42" {
		t.Fatalf("%+v %v", pr, err)
	}
	if read(t, e.live) != live || e.s.Status() != status || len(e.restarts) != 0 {
		t.Fatal("proposal changed live state")
	}
}

func TestProposeRejectsBeforeGitHub(t *testing.T) {
	e, p := proposalSetup(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected GitHub request") })
	for _, changes := range []map[string]string{
		nil, {"terminal": "1"}, {"job_logs": "yes"}, {"cloud_actions": "admin"}, {"prefix": "new"}, {"lanes": "0"}, {"lanes": "101"}, {"lanes": "+1"}, {"max_parked": "0"}, {"max_parked": "10001"}, {"max_runners": "-1"}, {"max_runners": "10001"},
		{"memory_budget": "0GiB"}, {"default_job_mem": "2GB"}, {"memory_budget": "1GiB\n[linux]"}, {"lanes": "3", "token_file": "secret"},
	} {
		p.Changes = changes
		if _, err := e.s.Propose(t.Context(), p); !errors.Is(err, errInvalid) {
			t.Errorf("%v: %v", changes, err)
		}
	}
	p.Changes = map[string]string{"lanes": "2"}
	for _, commit := range []string{"", proposalTip[:7], strings.Repeat("a", 40), proposalTip} {
		p.Commit = commit
		if commit == proposalTip {
			p.Source += "other"
		}
		if _, err := e.s.Propose(t.Context(), p); !errors.Is(err, errChanged) {
			t.Errorf("stale source: %v", err)
		}
	}
}

func TestProposeRejectsBeforeWrites(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
		want string
	}{
		{"auth", 401, "GitHub authentication failed (401)"},
		{"denied", 403, "GitHub request failed"},
		{"tag", 404, "config source must be a branch"},
		{"stale", 200, "config source or commit changed"},
		{"terminal", 200, errInvalid.Error()},
		{"noop", 200, "no config changes"},
		{"invalid", 200, "config validation failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var data string
			e, p := proposalSetup(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /repos/acme/infra/git/ref/heads/main":
					if test.code != 200 {
						http.Error(w, `{"message":"secret"}`, test.code)
						return
					}
					tip := proposalTip
					if test.name == "stale" {
						tip = strings.Repeat("b", 40)
					}
					_, _ = w.Write([]byte(`{"object":{"sha":"` + tip + `"}}`))
				case "GET /repos/acme/infra/contents/ci/config.toml":
					_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"` + base64.StdEncoding.EncodeToString([]byte(data)) + `"}`))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(500)
				}
			})
			data = read(t, e.live)
			if test.name == "invalid" {
				data += "secret = ]"
			}
			p.Changes = map[string]string{"memory_budget": "22528MiB", "lanes": "4"}
			if test.name == "terminal" {
				p.Changes = map[string]string{"terminal": "true", "cloud_actions": "safe"}
			}
			if _, err := e.s.Propose(t.Context(), p); err == nil || err.Error() != test.want {
				t.Errorf("got %v, want %s", err, test.want)
			}
		})
	}
}

func TestAddCloudTable(t *testing.T) {
	data := "[limits]\r\nlanes = 2\r\n"
	got := editProposal(data, map[string]string{"cloud_actions": "all", "terminal": "true"})
	if string(got) != data+"\r\n[cloud]\r\nactions = \"all\"\r\nterminal = true\r\n" {
		t.Fatalf("unexpected config %q", got)
	}
}
