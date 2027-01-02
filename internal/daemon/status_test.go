package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/jimeh/onejob/internal/compute"
	"github.com/jimeh/onejob/internal/config"
	"github.com/jimeh/onejob/internal/jobs"
	"github.com/jimeh/onejob/internal/jobs/github"
	"github.com/jimeh/onejob/internal/pool"
	"github.com/jimeh/onejob/internal/status"
)

// before returns a time before that of the snapshots here.
func before(d time.Duration) time.Time { return testTime.Add(-d) }

var testTime = time.Date(2026, 1, 2, 3, 4, 5, 6, time.FixedZone("somewhere", 3600))

// connections returns the report for a number of queues, of which the first ones are
// connected. The demand of all of them is known.
func connections(connected int, queues ...jobs.Queue) []jobs.QueueReport {
	var reports []jobs.QueueReport
	for i, q := range queues {
		r := jobs.QueueReport{Queue: q, DemandKnown: true}
		if i < connected {
			r.Connected, r.Answered = true, before(20*time.Second)
		}
		reports = append(reports, r)
	}
	return reports
}

// repositories returns queues of a runner set.
func repositories(set string, n int) []jobs.Queue {
	queues := []jobs.Queue{{RunnerSet: set, Name: "octo/alpha"}, {RunnerSet: set, Name: "octo/beta"}}
	for i := len(queues); i < n; i++ {
		queues = append(queues, jobs.Queue{RunnerSet: set, Name: fmt.Sprintf("octo/repo-%d", i)})
	}
	return queues
}

// usual is a daemon with jobs and without problems.
func usual() *snapshot {
	return &snapshot{
		at:     testTime,
		daemon: facts{started: before(3*time.Hour + 12*time.Minute), reloaded: before(14 * time.Minute)},
		pool: pool.Status{
			Services: []pool.ServiceStatus{{
				Name: "london", Machines: 3, Max: 4, Used: true,
				ListedAt: before(3 * time.Second), NeededSince: before(3 * time.Hour),
			}},
			Sets: []pool.SetStatus{
				{Jobs: "personal", Name: "linux", Running: 2, Max: 6},
				{Jobs: "personal", Name: "linux-large"},
			},
			Queues: []pool.QueueStatus{
				{Jobs: "personal", Set: "linux", Name: "octo/alpha", Waiting: 1},
				{Jobs: "personal", Set: "linux", Name: "octo/beta"},
			},
			Machines: []pool.MachineStatus{
				{
					Name: "onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2", Compute: "london", Jobs: "personal", Set: "linux",
					Queue: "octo/beta", State: pool.Running, CreatedAt: before(2 * time.Minute),
				},
				{
					Name: "onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3", Compute: "london", Jobs: "personal", Set: "linux",
					State: pool.Booting, CreatedAt: before(40 * time.Second),
				},
				{
					Name: "onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1", Compute: "london", Jobs: "personal", Set: "linux",
					Queue: "octo/alpha", Claimed: true, State: pool.Running, CreatedAt: before(6 * time.Minute),
				},
			},
		},
		reports: map[string]jobs.Report{"personal": {
			Queues: append(connections(58, repositories("linux", 60)...), connections(60, repositories("linux-large", 60)...)...),
		}},
	}
}

func text(t *testing.T, s *snapshot) string {
	t.Helper()
	var b strings.Builder
	if err := status.Write(&b, s.status("v1.2.3")); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Each text is complete, because people read it that way.
func TestStatusText(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(s *snapshot)
		want   string
	}{
		{"usual", func(*snapshot) {}, `
onejob is running since 3h12m, config reloaded 14m ago

COMPUTE  MACHINES  STATE
london   3 of 4    ok

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     58 of 60 connected
linux-large  0        0        0     60 of 60 connected

MACHINE                                RUNNER SET  QUEUE       STATE    AGE
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1  linux       octo/alpha  running  6m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2  linux       octo/beta   running  2m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3  linux       -           booting  40s

PROBLEMS
  none
`},
		{"fresh start", func(s *snapshot) {
			s.daemon = facts{started: before(5 * time.Second)}
			s.pool = pool.Status{
				Services: []pool.ServiceStatus{{Name: "london", Max: 4, Used: true, Since: before(5 * time.Second)}},
				Sets:     []pool.SetStatus{{Jobs: "personal", Name: "linux"}},
				Queues:   []pool.QueueStatus{{Jobs: "personal", Set: "linux", Name: "octo/alpha", Waiting: 1}},
				Reasons:  []pool.Reason{{Jobs: "personal", Set: "linux", Cause: pool.SetUnlisted, Compute: "london"}},
			}
			queues := connections(10, repositories("linux", 60)...)
			for i := range queues[10:] {
				queues[10+i].DemandKnown = false
			}
			s.reports = map[string]jobs.Report{"personal": {Queues: queues}}
		}, `
onejob is running since 5s

COMPUTE  MACHINES  STATE
london   0 of 4    waiting for the first list

RUNNER SET  WAITING  RUNNING  IDLE  QUEUES
linux       1+       0        0     10 of 60 connected

MACHINE  RUNNER SET  QUEUE  STATE  AGE
  none

PROBLEMS
  jobs of linux wait: compute config "london" was not listed yet
`},
		{"refused and no jobs", func(s *snapshot) {
			s.daemon.refused = before(2 * time.Minute)
			s.daemon.refusal = []string{"compute.london.max: must be a whole number of at least 0", "jobs: is missing"}
			s.pool = pool.Status{}
		}, `
onejob is running since 3h12m, config refused 2m ago

COMPUTE  MACHINES  STATE
  none

RUNNER SET  WAITING  RUNNING  IDLE  QUEUES
  none

MACHINE  RUNNER SET  QUEUE  STATE  AGE
  none

PROBLEMS
  the config was refused 2m ago, and the old one stays in use: compute.london.max: must be a whole number of at least 0
  the config was refused 2m ago, and the old one stays in use: jobs: is missing
`},
		{"paused and removed", func(s *snapshot) {
			s.pool.Services = []pool.ServiceStatus{
				{Name: "paris", Used: true, ListedAt: before(0), RemovableAt: testTime.Add(4*time.Minute + 5*time.Second)},
				{Name: "late", Used: true, ListedAt: before(0), RemovableAt: before(time.Second)},
				{Name: "empty", Used: true, ListedAt: before(0), Removable: true},
				{Name: "london", Machines: 2, Used: true, ListedAt: before(0)},
				{Name: "other", Max: 3, ListedAt: before(0), Removable: true},
				{Name: "rome", Machines: 1, Removed: true, ListedAt: before(time.Hour), FailingSince: before(59 * time.Minute), Failure: "no route"},
			}
			s.pool.Reasons = []pool.Reason{{Jobs: "personal", Set: "linux", Cause: pool.SetPaused}}
		}, `
onejob is running since 3h12m, config reloaded 14m ago

COMPUTE  MACHINES  STATE
empty    0 of 0    paused, can be removed
late     0 of 0    paused, can be removed after the next list
london   2 of 0    paused
other    0 of 3    not used, can be removed
paris    0 of 0    paused, can be removed in 4m
rome     1         cannot be listed, removed

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     58 of 60 connected
linux-large  0        0        0     60 of 60 connected

MACHINE                                RUNNER SET  QUEUE       STATE    AGE
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1  linux       octo/alpha  running  6m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2  linux       octo/beta   running  2m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3  linux       -           booting  40s

PROBLEMS
  compute config "rome" cannot be listed since 59m: no route
  jobs of linux wait: all compute configs of the runner set are paused
  compute config "rome" was removed, but still has 1 machine that onejob does not find after a restart
`},
		{"machines with trouble", func(s *snapshot) {
			s.pool.Machines = nil
			for i, m := range []pool.MachineStatus{
				{State: pool.Deleting, Trouble: pool.NotDeleted, Queue: "octo/alpha", Failure: "krystal: purge machine: 500", Since: before(time.Hour)},
				{State: pool.Booting, Trouble: pool.NotReady, Failure: "cannot connect to port 22", Since: before(6 * time.Minute)},
				{State: pool.Checking, Trouble: pool.NotChecked, Failure: "the machine cannot be checked", Since: before(6 * time.Minute)},
				{State: pool.Uncertain, Trouble: pool.NotRemoved, Queue: "octo/gone", Claimed: true, Failure: "github: cannot look up the runner", Since: before(5 * time.Minute)},
				{State: pool.Uncertain, Trouble: pool.NoSet, Queue: "octo/alpha", Claimed: true},
				{State: pool.Unclear, Trouble: pool.NotCreated, Failure: "krystal: create machine: timeout", Since: before(time.Minute)},
			} {
				m.Name, m.Compute, m.CreatedAt = fmt.Sprintf("onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa%d", i), "london", before(53*time.Hour)
				if m.Trouble != pool.NoSet {
					m.Jobs, m.Set = "personal", "linux"
				}
				s.pool.Machines = append(s.pool.Machines, m)
			}
		}, `
onejob is running since 3h12m, config reloaded 14m ago

COMPUTE  MACHINES  STATE
london   3 of 4    ok

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     58 of 60 connected
linux-large  0        0        0     60 of 60 connected

MACHINE                                RUNNER SET  QUEUE       STATE      AGE
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa4  -           unknown     uncertain  2d5h
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa0  linux       octo/alpha  deleting   2d5h
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1  linux       -           booting    2d5h
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2  linux       unknown     checking   2d5h
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3  linux       unknown     uncertain  2d5h
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa5  linux       -           unclear    2d5h

PROBLEMS
  machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa0 cannot be deleted since 1h: krystal: purge machine: 500
  machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1 is not ready since 6m: cannot connect to port 22
  machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2 cannot be checked since 6m, see the log
  the runner of machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3 cannot be removed since 5m, so the machine stays, and a job on it goes on: github: cannot look up the runner
  machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa4 belongs to no runner set of the config, so it stays until it stops or is too old
  it is not clear whether machine onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa5 exists, because its creation failed 1m ago: krystal: create machine: timeout
`},
		{"services that do not work", func(s *snapshot) {
			s.health = "listen tcp4 127.0.0.1:9180: bind: address already in use"
			s.pool.Services[0].FailingSince, s.pool.Services[0].Failure = before(6*time.Minute), "krystal: list machines: 503"
			s.problems = map[string][]string{"london": {"the groups are not ready: krystal: no answer"}}
			r := s.reports["personal"]
			r.Unreachable, r.Problems = before(7*time.Minute), []string{"cannot get the repositories from GitHub: timeout"}
			r.Queues = connections(1, repositories("linux", 6)...)
			for i := range r.Queues[1:] {
				q := &r.Queues[i+1]
				q.Failing, q.Failure = before(time.Duration(i+1)*time.Minute), "github: cannot open a session: HTTP 503"
			}
			r.Queues[5].Failure = "github: cannot open a session: HTTP 404"
			s.reports["personal"] = r
			s.pool.Reasons = []pool.Reason{
				{Jobs: "personal", Set: "linux", Cause: pool.TargetFailing, Compute: "london", Variant: "small", Since: before(6 * time.Minute)},
				{Jobs: "personal", Set: "linux", Cause: pool.TargetFailing, Compute: "london", Variant: "large", Since: before(6 * time.Minute)},
				{Jobs: "personal", Set: "linux", Cause: pool.TargetFull, Compute: "paris", Variant: "small"},
				{
					Jobs: "personal", Set: "linux", Cause: pool.TargetAvoided, Compute: "rome", Variant: "small",
					Since: before(time.Minute), Until: testTime.Add(9 * time.Minute), Failure: "its machine was never ready: stopped",
				},
				{
					Jobs: "personal", Set: "linux", Cause: pool.TargetRests, Compute: "rome", Variant: "large",
					Since: before(time.Minute), Until: testTime.Add(time.Minute), Failure: "krystal: create machine: 422",
				},
				{
					Jobs: "personal", Set: "linux", Cause: pool.QueueFailed, Queue: "octo/beta",
					Since: before(4 * time.Second), Until: testTime.Add(6 * time.Second), Failure: "github: cannot register the runner: HTTP 403",
				},
				{Jobs: "personal", Set: "linux-large", Cause: pool.SetFull},
				{Jobs: "personal", Set: "linux-large", Cause: pool.SetUnchecked},
				{Jobs: "personal", Set: "linux-large", Cause: pool.TargetPaused, Compute: "oslo", Variant: "small"},
			}
		}, `
onejob is running since 3h12m, config reloaded 14m ago

COMPUTE  MACHINES  STATE
london   3 of 4    cannot be listed

RUNNER SET   WAITING  RUNNING  IDLE  QUEUES
linux        1        2        0     1 of 6 connected
linux-large  unknown  0        0     0 of 0 connected

MACHINE                                RUNNER SET  QUEUE       STATE    AGE
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1  linux       octo/alpha  running  6m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2  linux       octo/beta   running  2m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3  linux       -           booting  40s

PROBLEMS
  compute config "london" cannot be listed since 6m: krystal: list machines: 503
  compute config "london": the groups are not ready: krystal: no answer
  jobs provider "personal" has no answer since 7m
  jobs provider "personal": cannot get the repositories from GitHub: timeout
  octo/repo-5 (linux) cannot get jobs since 5m: github: cannot open a session: HTTP 404
  octo/beta (linux), octo/repo-2 (linux), octo/repo-3 (linux) and 1 more cannot get jobs since 4m: github: cannot open a session: HTTP 503
  jobs of linux wait: compute config "london" cannot be listed since 6m
  jobs of linux wait: compute config "paris" is full
  jobs of linux wait: target rome/small failed 1m ago, and is avoided for up to 9m while there is another one: its machine was never ready: stopped
  jobs of linux wait: target rome/large failed 1m ago, and is not used for up to 1m: krystal: create machine: 422
  jobs of linux wait: no runner could be prepared for octo/beta, and the next attempt is in 6s: github: cannot register the runner: HTTP 403
  jobs of linux-large wait: the runner set has as many machines as its max allows
  jobs of linux-large wait: a machine that was found was not checked yet
  jobs of linux-large wait: compute config "oslo" is paused
  the health check does not work: listen tcp4 127.0.0.1:9180: bind: address already in use
`},
		{"stopping, with two jobs providers", func(s *snapshot) {
			s.daemon.stopping = before(12 * time.Second)
			s.pool.Sets = append(s.pool.Sets, pool.SetStatus{Jobs: "work", Name: "linux"})
			s.pool.Queues = append(s.pool.Queues, pool.QueueStatus{Jobs: "work", Set: "linux", Name: "octo/gamma", Waiting: 1})
			s.pool.Reasons = []pool.Reason{{Jobs: "work", Set: "linux", Cause: pool.TargetFull, Compute: "london", Variant: "small"}}
		}, `
onejob is stopping since 12s and waits for calls in progress

COMPUTE  MACHINES  STATE
london   3 of 4    ok

RUNNER SET            WAITING  RUNNING  IDLE  QUEUES
personal/linux        1        2        0     58 of 60 connected
personal/linux-large  0        0        0     60 of 60 connected
work/linux            1        0        0     -

MACHINE                                RUNNER SET      QUEUE       STATE    AGE
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1  personal/linux  octo/alpha  running  6m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa2  personal/linux  octo/beta   running  2m
onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa3  personal/linux  -           booting  40s

PROBLEMS
  jobs of work/linux wait: compute config "london" is full
`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := usual()
			tt.change(s)
			if got := text(t, s); got != strings.TrimPrefix(tt.want, "\n") {
				t.Errorf("text:\n%s\nwant:%s", got, tt.want)
			}
		})
	}
}

func TestStatusJSON(t *testing.T) {
	s := usual()
	s.pool.Sets = s.pool.Sets[:1]
	s.pool.Queues = s.pool.Queues[:1]
	s.pool.Machines = s.pool.Machines[2:]
	s.pool.Services[0].FailingSince, s.pool.Services[0].Failure = before(time.Minute), "no\nroute"
	s.reports["personal"] = jobs.Report{Queues: []jobs.QueueReport{{
		Queue: jobs.Queue{RunnerSet: "linux", Name: "octo/alpha"}, DemandKnown: true, Failing: before(time.Second),
		Failure: "github: no", NextAttempt: testTime.Add(time.Second),
	}}}
	data, err := json.MarshalIndent(s.status("v1.2.3"), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	const want = `{
  "format": 1,
  "onejob": "v1.2.3",
  "time": "2026-01-02T02:04:05Z",
  "started_at": "2026-01-01T22:52:05Z",
  "reload": {
    "last_success_at": "2026-01-02T01:50:05Z"
  },
  "compute": [
    {
      "name": "london",
      "machines": 3,
      "max": 4,
      "state": "failing",
      "listed_at": "2026-01-02T02:04:02Z",
      "failing_since": "2026-01-02T02:03:05Z",
      "error": "no\ufffdroute",
      "paused": false,
      "removed": false,
      "used": true,
      "removable": false
    }
  ],
  "runner_sets": [
    {
      "jobs": "personal",
      "name": "linux",
      "waiting": 1,
      "running": 2,
      "idle": 0,
      "min": 0,
      "max": 6,
      "queues": 1,
      "connected_queues": 0
    }
  ],
  "queues": [
    {
      "jobs": "personal",
      "runner_set": "linux",
      "name": "octo/alpha",
      "waiting": 1,
      "running": 1,
      "connected": false,
      "failing_since": "2026-01-02T02:04:04Z",
      "error": "github: no",
      "next_attempt_at": "2026-01-02T02:04:06Z"
    }
  ],
  "machines": [
    {
      "name": "onejob-3xamp1ea-3xamp1eb-aaaaaaaaaaa1",
      "compute": "london",
      "jobs": "personal",
      "runner_set": "linux",
      "queue": "octo/alpha",
      "state": "running",
      "created_at": "2026-01-02T01:58:05Z"
    }
  ],
  "problems": [
    {
      "code": "compute_not_listed",
      "text": "compute config \"london\" cannot be listed since 1m: no\ufffdroute"
    },
    {
      "code": "queues_failing",
      "text": "octo/alpha (linux) cannot get jobs since 1s: github: no"
    }
  ]
}`
	if got := strings.ReplaceAll(string(data), "\uFFFD", `\ufffd`); got != want {
		t.Errorf("JSON = %s", got)
	}

	// Nothing may be null.
	if data, err = json.Marshal((&snapshot{}).status("")); err != nil || strings.Contains(string(data), "null") {
		t.Errorf("JSON of nothing = %s, error = %v", data, err)
	}
}

// A number that is not known must not look like 0.
func TestStatusWaiting(t *testing.T) {
	served := func(name string, known bool) jobs.QueueReport {
		return jobs.QueueReport{Queue: jobs.Queue{RunnerSet: "linux", Name: name}, DemandKnown: known}
	}
	inPool := func(name string, waiting int) pool.QueueStatus {
		return pool.QueueStatus{Jobs: "ci", Set: "linux", Name: name, Waiting: waiting}
	}
	const missing = -1
	for name, tt := range map[string]struct {
		silent bool // the provider is no jobs.Reporter
		served []jobs.QueueReport
		pool   []pool.QueueStatus
		text   string
		set    int
		queues map[string]int
	}{
		"no queue yet": {text: "unknown", set: missing},
		"none is known": {
			served: []jobs.QueueReport{served("a", false), served("b", false)},
			text:   "unknown", set: missing, queues: map[string]int{"a": missing, "b": missing},
		},
		"none is known, but one has a machine": {
			served: []jobs.QueueReport{served("a", false)}, pool: []pool.QueueStatus{inPool("a", 0)},
			text: "unknown", set: missing, queues: map[string]int{"a": missing},
		},
		"none is known, but the pool has a job": {
			served: []jobs.QueueReport{served("a", false)}, pool: []pool.QueueStatus{inPool("a", 1)},
			text: "unknown", set: missing, queues: map[string]int{"a": missing},
		},
		"some are known": {
			served: []jobs.QueueReport{served("a", true), served("b", false)}, pool: []pool.QueueStatus{inPool("a", 2)},
			text: "2+", set: 2, queues: map[string]int{"a": 2, "b": missing},
		},
		"some are known, and the pool has a job of another one": {
			served: []jobs.QueueReport{served("a", true), served("b", false)},
			pool:   []pool.QueueStatus{inPool("a", 2), inPool("b", 3)},
			text:   "2+", set: 2, queues: map[string]int{"a": 2, "b": missing},
		},
		"some are known, without a job": {
			served: []jobs.QueueReport{served("a", true), served("b", false)},
			text:   "0+", set: 0, queues: map[string]int{"a": 0, "b": missing},
		},
		"all are known": {
			served: []jobs.QueueReport{served("a", true), served("b", true)}, pool: []pool.QueueStatus{inPool("a", 2)},
			text: "2", set: 2, queues: map[string]int{"a": 2, "b": 0},
		},
		"all are known, with a job each": {
			served: []jobs.QueueReport{served("a", true), served("b", true)},
			pool:   []pool.QueueStatus{inPool("a", 2), inPool("b", 3)},
			text:   "5", set: 5, queues: map[string]int{"a": 2, "b": 3},
		},
		"all are known, without a job": {
			served: []jobs.QueueReport{served("a", true)},
			text:   "0", set: 0, queues: map[string]int{"a": 0},
		},
		"one that is not served anymore": {
			served: []jobs.QueueReport{served("a", false)}, pool: []pool.QueueStatus{inPool("old", 0)},
			text: "0+", set: 0, queues: map[string]int{"a": missing, "old": 0},
		},
		"the provider does not tell": {
			silent: true, pool: []pool.QueueStatus{inPool("a", 3), inPool("b", 1)},
			text: "4", set: 4, queues: map[string]int{"a": 3, "b": 1},
		},
		"the provider does not tell, without a job": {silent: true, text: "0", set: 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := &snapshot{at: testTime, pool: pool.Status{
				Sets: []pool.SetStatus{{Jobs: "ci", Name: "linux"}}, Queues: tt.pool,
			}}
			s.daemon.config.Jobs = map[string]pool.Jobs{"ci": {}}
			if !tt.silent {
				s.reports = map[string]jobs.Report{"ci": {Queues: tt.served}}
			}
			_, row, _ := strings.Cut(text(t, s), "\nlinux ")
			if got := strings.Fields(row)[0]; got != tt.text {
				t.Errorf("text = %q, want %q", got, tt.text)
			}

			data, err := json.Marshal(s.status(""))
			if err != nil {
				t.Fatal(err)
			}
			type line struct {
				Name    string `json:"name"`
				Waiting *int   `json:"waiting"`
			}
			var got struct {
				Sets   []line `json:"runner_sets"`
				Queues []line `json:"queues"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			number := func(r line) int {
				if r.Waiting == nil {
					return missing
				}
				return *r.Waiting
			}
			if len(got.Sets) != 1 || number(got.Sets[0]) != tt.set {
				t.Errorf("JSON = %s, want %d for the runner set", data, tt.set)
			}
			queues := map[string]int{}
			for _, q := range got.Queues {
				queues[q.Name] = number(q)
			}
			if !maps.Equal(queues, tt.queues) {
				t.Errorf("queues = %v, want %v", queues, tt.queues)
			}
		})
	}
}

// changingJobs serves a queue whose demand changes around a report. The reports of a
// collection come before and after the state of the pool.
type changingJobs struct {
	fakeJobs
	known         bool
	before, after map[int]func() // by the number of the report
	reports       int
}

func (c *changingJobs) Report() jobs.Report {
	c.reports++
	if change := c.before[c.reports]; change != nil {
		change()
	}
	report := jobs.Report{Queues: []jobs.QueueReport{
		{Queue: jobs.Queue{RunnerSet: "set", Name: "a"}, DemandKnown: c.known},
	}}
	if change := c.after[c.reports]; change != nil {
		change()
	}
	return report
}

// The parts are asked one after another, and a demand can change in between.
func TestCollectWhileDemandChanges(t *testing.T) {
	const missing = -1
	for name, tt := range map[string]struct {
		known, changes bool // whether the demand is known at first, and whether that changes
		second         bool // the change comes right before the second report
		want           int
	}{
		"known all the time":                      {known: true, want: 2},
		"never known":                             {want: missing},
		"given up before the pool is asked":       {known: true, changes: true, want: missing},
		"given up after the pool was asked":       {known: true, changes: true, second: true, want: missing},
		"first reported before the pool is asked": {changes: true, want: missing},
		"first reported after the pool was asked": {changes: true, second: true, want: missing},
	} {
		t.Run(name, func(t *testing.T) {
			ci := &changingJobs{fakeJobs: fakeJobs{run: untilCanceled}}
			d, err := newDaemon(&parts{pool: pool.Config{
				Compute: map[string]pool.Compute{"one": {Provider: &fakeCompute{}, Max: 1}},
				Jobs: map[string]pool.Jobs{"ci": {Provider: ci, RunnerSets: map[string]pool.RunnerSet{
					"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
				}}},
			}}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			// It does both in the same order as the provider for GitHub.
			report := func() {
				d.pool.For("ci").SetDemand(jobs.Queue{RunnerSet: "set", Name: "a"}, 2)
				ci.known = true
			}
			giveUp := func() {
				ci.known = false
				d.pool.For("ci").SetDemand(jobs.Queue{RunnerSet: "set", Name: "a"}, 0)
			}
			change := report
			if tt.known {
				report()
				change = giveUp
			}
			switch {
			case tt.changes && tt.second:
				ci.before = map[int]func(){2: change}
			case tt.changes:
				ci.after = map[int]func(){1: change}
			}

			s := d.collect().status("")
			if ci.reports != 2 || len(s.RunnerSets) != 1 || len(s.Queues) != 1 {
				t.Fatalf("%d reports, runner sets = %+v, queues = %+v", ci.reports, s.RunnerSets, s.Queues)
			}
			for what, waiting := range map[string]*int{"runner set": s.RunnerSets[0].Waiting, "queue": s.Queues[0].Waiting} {
				got := missing
				if waiting != nil {
					got = *waiting
				}
				if got != tt.want {
					t.Errorf("%s: %d jobs wait, want %d", what, got, tt.want)
				}
			}
		})
	}
}

// The pool can have a jobs provider that was not asked yet.
func TestCollectDuringReload(t *testing.T) {
	first := &changingJobs{fakeJobs: fakeJobs{run: untilCanceled}}
	second := &changingJobs{fakeJobs: fakeJobs{run: untilCanceled}}
	config := func(providers map[string]jobs.Provider) pool.Config {
		cfg := pool.Config{
			Compute: map[string]pool.Compute{"one": {Provider: &fakeCompute{}, Max: 1}}, Jobs: map[string]pool.Jobs{},
		}
		for name, provider := range providers {
			cfg.Jobs[name] = pool.Jobs{Provider: provider, RunnerSets: map[string]pool.RunnerSet{
				"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
			}}
		}
		return cfg
	}
	d, err := newDaemon(&parts{pool: config(map[string]jobs.Provider{"first": first})}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	first.after = map[int]func(){1: func() {
		next := config(map[string]jobs.Provider{"first": first, "second": second})
		if err := d.pool.Reconfigure(next, func() {}); err != nil {
			t.Error(err)
		}
	}}
	sets := d.collect().status("").RunnerSets
	if len(sets) != 2 {
		t.Fatalf("runner sets = %+v, want two", sets)
	}
	for _, set := range sets {
		if set.Waiting != nil {
			t.Errorf("%s: %d jobs wait, want no number", set.Jobs, *set.Waiting)
		}
	}
}

// The longest answer of GitHub that names a cause in the middle.
const refusal = "github: cannot open a session: HTTP 401, check the client ID and the private key, that " +
	"the GitHub App is installed on the repository or account and has the permissions it needs, and that the " +
	"name in the config is right"

// What failed and the cause are in the sentence however many names come before them.
func TestProblemKeepsCause(t *testing.T) {
	s := usual()
	r := jobs.Report{Queues: append(
		connections(0, repositories("linux", 4)...), connections(0, repositories("linux-large", 4)...)...)}
	for i := range r.Queues {
		r.Queues[i].Failing, r.Queues[i].Failure = before(time.Minute), refusal
	}
	s.reports["personal"] = r
	const want = "octo/alpha (linux), octo/alpha (linux-large), octo/beta (linux) and 5 more " +
		"cannot get jobs since 1m: " + refusal
	if got := text(t, s); !strings.Contains(got, "\n  "+want+"\n") {
		t.Errorf("text:\n%s\nwant %s", got, want)
	}
	data, err := json.Marshal(s.status(""))
	if err != nil {
		t.Fatal(err)
	}
	var got status.Status
	if err := json.Unmarshal(data, &got); err != nil || len(got.Problems) != 1 || string(got.Problems[0].Text) != want {
		t.Errorf("problems = %q, error = %v, want %s", got.Problems, err, want)
	}
}

// The names can be long. The begin and the end of each must be in the status, and so must how
// old the image is and what to do.
func TestOldImage(t *testing.T) {
	const rest = " was 72d old when a new machine pulled it 3h12m ago; " +
		"GitHub gives no jobs to runners without updates for 63 days, so use a newer image\n"
	digest := strings.TrimSuffix(github.DefaultImage, ":latest") + "@sha256:" + strings.Repeat("0", 64)
	long := strings.Repeat("x", 400)
	for name, tt := range map[string]struct {
		set, image string
		want       []string
	}{
		"usual":  {"linux", "", []string{`runner set "linux": image "` + github.DefaultImage + `"` + rest}},
		"digest": {"linux", digest, []string{`runner set "linux": image "` + digest + `"` + rest}},
		"long names": {"set" + long + "1", "image" + long + "2", []string{
			`runner set "setxxx`, `xxx1": image "imagexxx`, `xxx2"` + rest,
		}},
		"quotation marks": {strings.Repeat(`"`, 400), "image" + long + "2", []string{
			`runner set "\"`, `\"": image "imagexxx`, `xxx2"` + rest,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := gitHubConfig("octo/alpha")
				cfg.RunnerSets = map[string]github.RunnerSet{tt.set: {Image: tt.image}}
				p, err := github.New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(testTime))
				p.ReadNote(tt.set, before(72*24*time.Hour).Format(time.RFC3339Nano)+"\n")
				time.Sleep(3*time.Hour + 12*time.Minute)
				s := usual()
				s.reports["personal"] = p.Report()
				got := text(t, s)
				for _, want := range tt.want {
					if !strings.Contains(got, want) {
						t.Errorf("text:\n%s\nwant %s", got, want)
					}
				}
			})
		})
	}
}

// Every part can be too long, and each is cut on its own.
func TestLongProblems(t *testing.T) {
	// Each part has its own begin and end. Quotation marks double the length of a name that
	// is put in quotation marks.
	parts := 0
	long := func() string {
		parts++
		return fmt.Sprintf("<%d\n%s %d>", parts, strings.Repeat(`"`, 500), parts)
	}
	s := usual()
	s.health = long()
	s.daemon.refused, s.daemon.refusal = before(time.Minute), []string{long()}
	s.pool = pool.Status{Services: []pool.ServiceStatus{
		{Name: long(), FailingSince: before(time.Minute), Failure: long()},
		{Name: long(), Machines: 1, Removed: true, ListedAt: before(0)},
	}}
	s.problems = map[string][]string{long(): {long()}}
	r := jobs.Report{Unreachable: before(time.Hour), Problems: []string{long()}}
	failure := long()
	for range maxNames {
		r.Queues = append(r.Queues, jobs.QueueReport{
			Queue: jobs.Queue{RunnerSet: long(), Name: long()}, Failing: before(time.Minute), Failure: failure,
		})
	}
	s.reports = map[string]jobs.Report{long(): r}
	for _, cause := range []pool.Cause{
		pool.SetUnlisted, pool.TargetPaused, pool.TargetFailing, pool.TargetFull, pool.TargetRests,
		pool.TargetAvoided, pool.QueueFailed,
	} {
		s.pool.Reasons = append(s.pool.Reasons, pool.Reason{
			Cause: cause, Jobs: long(), Set: long(), Queue: long(), Compute: long(), Variant: long(), Failure: long(),
		})
	}
	for trouble := range machineCodes {
		s.pool.Machines = append(s.pool.Machines, pool.MachineStatus{
			Name: long(), Jobs: long(), Set: long(), Trouble: trouble, Failure: long(),
		})
	}

	data, err := json.Marshal(s.status(""))
	if err != nil {
		t.Fatal(err)
	}
	var sent struct{ Problems []struct{ Code, Text string } }
	if err := json.Unmarshal(data, &sent); err != nil {
		t.Fatal(err)
	}
	lines, begin := text(t, s), regexp.MustCompile(`<(\d+)`)
	got := map[string]int{} // how many parts the sentences of each kind have
	for _, p := range sent.Problems {
		if !strings.Contains(lines, "\n  "+p.Text+"\n") || strings.ContainsFunc(p.Text, unicode.IsControl) {
			t.Errorf("%s is not one line of the text: %s", p.Code, p.Text)
		}
		found := begin.FindAllStringSubmatch(p.Text, -1)
		got[p.Code] += len(found)
		for _, part := range found {
			if !strings.Contains(p.Text, " "+part[1]+">") {
				t.Errorf("%s has no end of part %s: %s", p.Code, part[1], p.Text)
			}
		}
		if cuts := strings.Count(p.Text, "…"); cuts != len(found) {
			t.Errorf("%s has %d cuts in %d parts: %s", p.Code, cuts, len(found), p.Text)
		}
	}
	want := map[string]int{
		codeReload: 1, codeListing: 2, codeCompute: 2, codeUnreachable: 1, codeJobs: 2, codeRemoved: 1, codeHealth: 1,
		codeQueues: 3*maxNames + 1, codeWaiting: 7*2 + 13,
		"machine_not_deleted": 2, "machine_without_runner_set": 1, "machine_unclear": 2, "machine_not_ready": 2,
		"machine_not_checked": 1, "runner_not_removed": 2,
	}
	if !maps.Equal(got, want) {
		t.Errorf("parts = %v, want %v", got, want)
	}
}

// A job with root access can put any text there.
func TestForgedQueue(t *testing.T) {
	for name, tt := range map[string]struct {
		queue   string
		claimed bool
		want    string
	}{
		"a queue that is served":    {"octo/alpha", true, "octo/alpha"},
		"one of another runner set": {"octo/repo-9", true, ""},
		"any text":                  {"octo/\x1b[2Jalpha", true, ""},
		"one that onejob chose":     {"octo/gone", false, "octo/gone"},
		// The pool has it, but no provider does anymore.
		"one that was served": {"octo/old", true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := usual()
			s.reports["personal"] = jobs.Report{Queues: append(
				connections(2, repositories("linux", 2)...), connections(60, repositories("linux-large", 60)...)...,
			)}
			s.pool.Queues = append(s.pool.Queues, pool.QueueStatus{Jobs: "personal", Set: "linux", Name: "octo/old"})
			s.pool.Machines = s.pool.Machines[:1]
			s.pool.Machines[0].Queue, s.pool.Machines[0].Claimed = tt.queue, tt.claimed
			if got := s.status("").Machines[0].Queue; string(got) != tt.want {
				t.Errorf("queue = %q, want %q", string(got), tt.want)
			}
		})
	}
}

func TestListHangs(t *testing.T) {
	s := usual()
	c := &s.pool.Services[0]
	for _, tt := range []struct {
		since, listed time.Time
		want          string
	}{
		{before(listLimit), time.Time{}, status.StateWaiting},
		{before(listLimit + 1), time.Time{}, status.StateFailing},
		{before(time.Hour), before(listLimit), status.StateOK},
		{before(time.Hour), before(listLimit + 1), status.StateFailing},
	} {
		c.Since, c.ListedAt = tt.since, tt.listed
		if got := s.status("").Compute[0]; got.State != tt.want || got.FailingSince.IsZero() != (tt.want != status.StateFailing) {
			t.Errorf("since %v, listed at %v: %+v, want %s", tt.since, tt.listed, got, tt.want)
		}
	}
}

// Nobody lists machines anymore once onejob stops, which is no outage.
func TestLongStop(t *testing.T) {
	s := usual()
	s.daemon.stopping = before(20 * time.Minute)
	c := &s.pool.Services[0]
	c.ListedAt, c.NeededSince = before(21*time.Minute), before(time.Hour)
	if got := s.status(""); !s.ready() || got.Compute[0].State != status.StateOK || len(got.Problems) > 0 {
		t.Errorf("ready = %v, state %s, problems %v, want none", s.ready(), got.Compute[0].State, got.Problems)
	}

	c.ListedAt = before(25 * time.Minute)
	if s.ready() || s.status("").Compute[0].State != status.StateFailing {
		t.Error("an outage that lasted for 5 minutes before the stop is gone")
	}
}

// Only what was so when the stop began counts, and the status and the health check agree.
func TestStopKeepsOutage(t *testing.T) {
	for name, tt := range map[string]struct {
		before bool // whether the outage begins before the stop
	}{
		"before the stop": {true}, "because of the stop": {false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ci := &reporter{fakeJobs: fakeJobs{run: oneJob}}
				release := make(chan struct{})
				c := &fakeCompute{create: func(context.Context) { <-release }} // keeps it from ending
				d, err := newDaemon(&parts{config: config.Config{KeyFile: keyFile(t)}, pool: pool.Config{
					Compute: map[string]pool.Compute{"one": {Provider: c, Max: 1}},
					Jobs: map[string]pool.Jobs{"ci": {Provider: ci, RunnerSets: map[string]pool.RunnerSet{
						"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
					}}},
				}}, slog.New(slog.DiscardHandler))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				h := d.newHealth(ctx, time.Now())
				result := make(chan error, 1)
				go func() { result <- d.Run(ctx, nil, nil) }()
				began := time.Now()
				if tt.before {
					ci.unreachable.Store(&began)
				}
				check := func(when string) {
					t.Helper()
					synctest.Wait()
					wantHealth(t, h, when, true, !tt.before)
					s, err := d.collector.get(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					var got, want []status.Problem
					if tt.before {
						want = []status.Problem{{Code: codeUnreachable, Text: status.Sentence(
							fmt.Sprintf("jobs provider \"ci\" has no answer since %s", s.ago(began)))}}
					}
					if got = s.status("").Problems; !slices.Equal(got, want) {
						t.Errorf("%s: problems = %q, want %q", when, got, want)
					}
				}
				time.Sleep(9 * time.Minute)
				check("before the stop")

				cancel()
				synctest.Wait()
				if tt.before {
					ci.unreachable.Store(nil)
				} else {
					ci.unreachable.Store(new(time.Now()))
				}
				for range 4 {
					time.Sleep(5 * time.Minute)
					check("while it stops")
				}
				close(release)
				if err := <-result; err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// foundCompute has one machine, which has a runner already.
type foundCompute struct {
	fakeCompute
	machine compute.Machine
	queue   string
}

func (f *foundCompute) List(context.Context) ([]compute.Machine, error) {
	return []compute.Machine{f.machine}, nil
}

func (f *foundCompute) Check(context.Context, compute.Machine) (compute.Status, error) {
	return compute.Status{Ready: true, Queue: f.queue}, nil
}

// slowJobs serves a queue, but has not asked for its demand yet. The runner has a job.
type slowJobs struct{ fakeJobs }

func (slowJobs) Report() jobs.Report {
	return jobs.Report{Queues: []jobs.QueueReport{{Queue: jobs.Queue{RunnerSet: "set", Name: "a"}}}}
}

func (slowJobs) RemoveRunner(context.Context, jobs.Queue, string) (bool, error) { return false, nil }

// After a restart, a machine has its runner before the demand of the queue is known.
func TestRunningAfterRestart(t *testing.T) {
	for queue, want := range map[string]int{"a": 1, "forged": 0} {
		t.Run(queue, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &foundCompute{queue: queue, machine: compute.Machine{
					ID: "1", Name: compute.NewName(compute.ConfigTag("one"), compute.SetTag("ci", "set")),
					State: compute.StateRunning, CreatedAt: time.Now(),
				}}
				d, err := newDaemon(&parts{config: config.Config{KeyFile: keyFile(t)}, pool: pool.Config{
					Compute: map[string]pool.Compute{"one": {Provider: c, Max: 1}},
					Jobs: map[string]pool.Jobs{"ci": {
						Provider: slowJobs{fakeJobs{run: untilCanceled}},
						RunnerSets: map[string]pool.RunnerSet{
							"set": {Targets: []pool.Target{{Compute: "one", Variant: "small"}}},
						},
					}},
				}}, slog.New(slog.DiscardHandler))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				result := make(chan error, 1)
				go func() { result <- d.Run(ctx, nil, nil) }()
				time.Sleep(time.Minute)
				synctest.Wait()
				s := d.collect().status("")
				if len(s.RunnerSets) != 1 || s.RunnerSets[0].Running != 1 {
					t.Errorf("runner sets = %+v, want one with a running job", s.RunnerSets)
				}
				if len(s.Queues) != 1 || s.Queues[0].Name != "a" || s.Queues[0].Running != want {
					t.Errorf("queues = %+v, want only a with %d running", s.Queues, want)
				}
				if len(d.pool.Status().Queues) != 0 {
					t.Error("the status made a queue in the pool")
				}
				cancel()
				if err := <-result; err != nil {
					t.Error(err)
				}
			})
		})
	}
}

func TestCollector(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var count atomic.Int32
		c := newCollector(func() *snapshot {
			count.Add(1)
			return &snapshot{at: time.Now()}
		})
		var callers sync.WaitGroup
		for range 100 {
			callers.Go(func() {
				for range 30 {
					if s, err := c.get(t.Context()); err != nil || time.Since(s.at) >= reuse {
						t.Errorf("a state from %v, error = %v", s.at, err)
					}
					time.Sleep(100 * time.Millisecond)
				}
			})
		}
		callers.Wait()
		if got := count.Load(); got != 3 {
			t.Errorf("%d collections in 3 seconds, want 3", got)
		}
	})
}

// A part that hangs must not hold up those who ask, and there must not be more and more
// collections that hang.
func TestCollectorHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var count atomic.Int32
		release := make(chan struct{})
		c := newCollector(func() *snapshot {
			count.Add(1)
			<-release
			return &snapshot{at: time.Now()}
		})
		for range 3 {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			if _, err := c.get(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error = %v", err)
			}
			cancel()
		}
		if got := count.Load(); got != 1 {
			t.Errorf("%d collections, want 1", got)
		}
		close(release)
		synctest.Wait()
		if _, err := c.get(t.Context()); err != nil {
			t.Error(err)
		}
	})
}
