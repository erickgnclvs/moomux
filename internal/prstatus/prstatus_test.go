package prstatus

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
)

type fakeRunner struct {
	out string
	err error
	// graphql, when set, answers the `gh api graphql` review-thread call;
	// out answers `gh pr view`.
	graphql string
	// dir/args record the first call only — Fetch may follow up with the
	// review-thread lookup, and the assertions are all about `gh pr view`.
	dir  string
	args []string
	n    int
}

func (f *fakeRunner) Run(dir string, args ...string) (string, error) {
	f.n++
	if f.n == 1 {
		f.dir, f.args = dir, args
	}
	if f.err != nil {
		return "", f.err
	}
	if len(args) > 1 && args[0] == "api" {
		return f.graphql, nil
	}
	return f.out, nil
}

func TestFetch(t *testing.T) {
	c := &Client{Runner: &fakeRunner{out: `{"url":"https://github.com/example/repo/pull/1","state":"OPEN","mergeable":"CONFLICTING","statusCheckRollup":[]}`}}
	pr, err := c.Fetch("", "https://github.com/example/repo/pull/1")
	if err != nil {
		t.Fatal(err)
	}
	want := Info{State: "OPEN", Mergeable: "CONFLICTING", CI: "NONE"}
	if !reflect.DeepEqual(pr.Info, want) {
		t.Fatalf("Fetch() = %+v, want %+v", pr.Info, want)
	}
	if pr.URL != "https://github.com/example/repo/pull/1" {
		t.Errorf("Fetch() URL = %q, want the PR's own URL", pr.URL)
	}
}

func TestFetchCheckTimings(t *testing.T) {
	r := &fakeRunner{out: `{"url":"https://github.com/example/repo/pull/7","state":"OPEN","statusCheckRollup":[
		{"__typename":"CheckRun","name":"build","workflowName":"CI","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-12-06T03:20:00Z","completedAt":"2026-12-06T03:20:10Z"},
		{"__typename":"CheckRun","name":"build","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-06T03:21:00Z","completedAt":"2026-12-06T03:22:30Z"},
		{"__typename":"CheckRun","name":"test","status":"IN_PROGRESS","startedAt":"2026-12-06T03:22:30Z","completedAt":"0001-01-01T00:00:00Z"},
		{"__typename":"CheckRun","name":"lint","status":"QUEUED","startedAt":"0001-01-01T00:00:00Z"},
		{"__typename":"CheckRun","name":"skipped","status":"COMPLETED","conclusion":"SKIPPED","startedAt":"2026-12-06T03:20:00Z","completedAt":"0001-01-01T00:00:00Z"},
		{"__typename":"StatusContext","context":"external","state":"SUCCESS"}
	]}`}
	pr, err := (&Client{Runner: r}).Fetch("/wt/a", "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.CI != "PENDING" {
		t.Errorf("CI = %q, want PENDING", pr.CI)
	}
	wire, err := json.Marshal(pr.Info)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"state":"OPEN","mergeable":"","ci":"PENDING","unresolved":0,"checks":[{"name":"build","workflow":"CI","started_at":"2026-12-06T03:21:00Z","completed_at":"2026-12-06T03:22:30Z"},{"name":"test","started_at":"2026-12-06T03:22:30Z"}]}`
	if string(wire) != want {
		t.Errorf("PR status on the wire = %s, want %s", wire, want)
	}
}

// TestFetchBranchReportsURLAndTicket: with no PR URL to look up, Fetch
// resolves the branch's PR in dir and reports both the URL to attach and any
// ticket link the PR carries.
func TestFetchBranchReportsURLAndTicket(t *testing.T) {
	r := &fakeRunner{out: `{"url":"https://github.com/example/repo/pull/7","title":"Fix the thing","body":"Closes https://linear.app/acme/issue/ENG-412 finally.","state":"OPEN","statusCheckRollup":[]}`}
	c := &Client{Runner: r}
	pr, err := c.Fetch("/wt/a", "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.URL != "https://github.com/example/repo/pull/7" {
		t.Errorf("URL = %q, want the discovered PR URL", pr.URL)
	}
	if pr.Ticket != "https://linear.app/acme/issue/ENG-412" {
		t.Errorf("Ticket = %q, want the linear link with its trailing text dropped", pr.Ticket)
	}
	if r.dir != "/wt/a" {
		t.Errorf("gh ran in %q, want the worktree", r.dir)
	}
	if slices.Contains(r.args, "https://github.com/example/repo/pull/7") {
		t.Error("a branch lookup must not pass a PR argument")
	}
}

// TestFetchNoURL: gh returning a response without a URL is treated as a
// failed lookup rather than a session tagged with an empty PR.
func TestFetchNoURL(t *testing.T) {
	c := &Client{Runner: &fakeRunner{out: `{"state":"OPEN","statusCheckRollup":[]}`}}
	if _, err := c.Fetch("/wt/a", ""); err == nil {
		t.Fatal("expected an error when the response carries no URL")
	}
}

func TestTicketIn(t *testing.T) {
	cases := []struct {
		name, title, body, want string
	}{
		{"none", "Fix the thing", "no links here", ""},
		{"asana in body", "Fix", "ticket: https://app.asana.com/0/123/456", "https://app.asana.com/0/123/456"},
		{"jira in title", "PROJ-1 https://acme.atlassian.net/browse/PROJ-412", "", "https://acme.atlassian.net/browse/PROJ-412"},
		{"title wins over body", "https://linear.app/acme/issue/ENG-1", "https://app.asana.com/0/9/9", "https://linear.app/acme/issue/ENG-1"},
		{"markdown link", "Fix", "see [the ticket](https://linear.app/acme/issue/ENG-2).", "https://linear.app/acme/issue/ENG-2"},
		{"inline code", "Fix", "ticket: `https://linear.app/acme/issue/ENG-3/the-slug`", "https://linear.app/acme/issue/ENG-3/the-slug"},
		{"bare key is not a link", "PROJ-412: fix the thing", "refs PROJ-412", ""},
		{"unknown host ignored", "Fix", "https://tickets.example.com/T-1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ticketIn(tc.title, tc.body); got != tc.want {
				t.Fatalf("ticketIn() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchRunnerError(t *testing.T) {
	c := &Client{Runner: &fakeRunner{err: errors.New("gh: not authenticated")}}
	if _, err := c.Fetch("", "https://github.com/example/repo/pull/1"); err == nil {
		t.Fatal("expected an error when the gh call fails")
	}
}

// TestAggregateCI guards the CI-status rollup logic: a single failing check
// wins outright regardless of what else is present, a still-running check
// (without any failure) reports PENDING, all-success reports PASSING, and no
// checks at all reports NONE.
func TestAggregateCI(t *testing.T) {
	cases := []struct {
		name   string
		checks []rawCheck
		want   string
	}{
		{"no checks", nil, "NONE"},
		{
			"all success",
			[]rawCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}, {Status: "COMPLETED", Conclusion: "SUCCESS"}},
			"PASSING",
		},
		{
			"one failing among successes",
			[]rawCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}, {Status: "COMPLETED", Conclusion: "FAILURE"}},
			"FAILING",
		},
		{
			"one still running, none failed",
			[]rawCheck{{Status: "COMPLETED", Conclusion: "SUCCESS"}, {Status: "IN_PROGRESS"}},
			"PENDING",
		},
		{
			"pending check alongside a failure still reports failing",
			[]rawCheck{{Status: "IN_PROGRESS"}, {Status: "COMPLETED", Conclusion: "FAILURE"}},
			"FAILING",
		},
		{
			"run cancelled by a newer successful run of the same job",
			[]rawCheck{
				{Name: "build", WorkflowName: "CI", StartedAt: "2026-09-30T12:55:43Z", Status: "COMPLETED", Conclusion: "CANCELLED"},
				{Name: "build", WorkflowName: "CI", StartedAt: "2026-09-30T12:55:49Z", Status: "COMPLETED", Conclusion: "SUCCESS"},
			},
			"PASSING",
		},
		{
			"newer run of a job is queued, older one failed",
			[]rawCheck{
				{Name: "build", WorkflowName: "CI", StartedAt: "2026-09-30T12:55:43Z", Status: "COMPLETED", Conclusion: "FAILURE"},
				{Name: "build", WorkflowName: "CI", StartedAt: "0001-01-01T00:00:00Z", Status: "QUEUED"},
			},
			"PENDING",
		},
		{
			"latest run of a job cancelled still fails",
			[]rawCheck{
				{Name: "build", WorkflowName: "CI", StartedAt: "2026-09-30T12:55:49Z", Status: "COMPLETED", Conclusion: "CANCELLED"},
				{Name: "build", WorkflowName: "CI", StartedAt: "2026-09-30T12:55:43Z", Status: "COMPLETED", Conclusion: "SUCCESS"},
			},
			"FAILING",
		},
		{
			"legacy StatusContext failure",
			[]rawCheck{{Typename: "StatusContext", State: "FAILURE"}},
			"FAILING",
		},
		{
			"legacy StatusContext pending",
			[]rawCheck{{Typename: "StatusContext", State: "PENDING"}},
			"PENDING",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aggregateCI(latestRuns(tc.checks)); got != tc.want {
				t.Fatalf("aggregateCI(%+v) = %q, want %q", tc.checks, got, tc.want)
			}
		})
	}
}

// TestFetchCountsUnresolvedThreads: an open PR's unresolved review threads
// are counted, resolved ones ignored, and the lookup runs against the PR URL
// rather than a directory.
func TestFetchCountsUnresolvedThreads(t *testing.T) {
	r := &fakeRunner{
		out:     `{"url":"https://github.com/example/repo/pull/7","state":"OPEN","statusCheckRollup":[]}`,
		graphql: `{"data":{"resource":{"reviewThreads":{"nodes":[{"isResolved":false},{"isResolved":true},{"isResolved":false}]}}}}`,
	}
	pr, err := (&Client{Runner: r}).Fetch("/wt/a", "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Unresolved != 2 {
		t.Errorf("Unresolved = %d, want 2", pr.Unresolved)
	}
	if r.n != 2 {
		t.Errorf("gh called %d times, want a follow-up review-thread lookup", r.n)
	}
}

// TestFetchSkipsThreadsWhenMerged: a merged PR's comments are nobody's
// problem, so the second gh call isn't made at all.
func TestFetchSkipsThreadsWhenMerged(t *testing.T) {
	r := &fakeRunner{out: `{"url":"https://github.com/example/repo/pull/7","state":"MERGED","statusCheckRollup":[]}`}
	pr, err := (&Client{Runner: r}).Fetch("", "https://github.com/example/repo/pull/7")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Unresolved != 0 || r.n != 1 {
		t.Errorf("Unresolved = %d after %d gh calls, want 0 after 1", pr.Unresolved, r.n)
	}
}

// TestFetchSurvivesThreadLookupFailure: a broken review-thread lookup
// degrades to a zero count instead of failing the whole status fetch.
func TestFetchSurvivesThreadLookupFailure(t *testing.T) {
	r := &fakeRunner{
		out:     `{"url":"https://github.com/example/repo/pull/7","state":"OPEN","statusCheckRollup":[]}`,
		graphql: `not json`,
	}
	pr, err := (&Client{Runner: r}).Fetch("", "https://github.com/example/repo/pull/7")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Unresolved != 0 {
		t.Errorf("Unresolved = %d, want 0", pr.Unresolved)
	}
}
