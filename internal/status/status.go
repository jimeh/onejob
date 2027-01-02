// Package status defines what a running onejob tells about itself, and how a command on
// the same computer asks for it.
package status

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Format is the version of Status as JSON. Within one version, fields and codes are only
// added. Every field except for the format can be left out if it is not known or does not
// apply.
const Format = 1

// Status is what onejob does at one moment. A time that is zero or a field that is left
// out is not known or does not apply. The JSON has no such fields.
type Status struct {
	Format int `json:"format"`
	// Onejob is the version of the process that answers.
	Onejob        Text        `json:"onejob"`
	Time          time.Time   `json:"time"`
	StartedAt     time.Time   `json:"started_at"`
	StoppingSince time.Time   `json:"stopping_since,omitzero"`
	Reload        Reload      `json:"reload"`
	Compute       []Compute   `json:"compute"`
	RunnerSets    []RunnerSet `json:"runner_sets"`
	Queues        []Queue     `json:"queues"`
	Machines      []Machine   `json:"machines"`
	Problems      []Problem   `json:"problems"`
}

// Reload is about reading the config again.
type Reload struct {
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
	// RefusedAt and Problems are only there if the last attempt was refused.
	RefusedAt time.Time `json:"refused_at,omitzero"`
	Problems  []Text    `json:"problems,omitempty"`
}

// The states of a compute config. Waiting means that its first list has not ended, and
// failing that its machines cannot be listed.
const (
	StateOK      = "ok"
	StateWaiting = "waiting"
	StateFailing = "failing"
)

// Compute is a compute config.
type Compute struct {
	Name     Text `json:"name"`
	Machines int  `json:"machines"`
	// Max is not there if the config does not have the compute config anymore.
	Max          *int      `json:"max,omitempty"`
	State        string    `json:"state"`
	ListedAt     time.Time `json:"listed_at,omitzero"`
	FailingSince time.Time `json:"failing_since,omitzero"`
	Error        Text      `json:"error,omitempty"`
	Paused       bool      `json:"paused"`
	Removed      bool      `json:"removed"`
	Used         bool      `json:"used"`
	// Removable means that it can be removed from the config now, and RemovableAt is when
	// that can be at the earliest.
	Removable   bool      `json:"removable"`
	RemovableAt time.Time `json:"removable_at,omitzero"`
}

// RunnerSet is a runner set of the config.
type RunnerSet struct {
	Jobs Text `json:"jobs"`
	Name Text `json:"name"`
	// Waiting is the sum of the queues whose number is known. It is not there if that is
	// none of them.
	Waiting *int `json:"waiting,omitempty"`
	Running int  `json:"running"`
	Idle    int  `json:"idle"`
	Min     int  `json:"min"`
	// Max is not there if only the compute configs limit the runner set.
	Max *int `json:"max,omitempty"`
	// Queues and ConnectedQueues are not there if the jobs provider does not tell.
	Queues          *int `json:"queues,omitempty"`
	ConnectedQueues *int `json:"connected_queues,omitempty"`
}

// Queue is a queue that is served, or that still has jobs or machines.
type Queue struct {
	Jobs      Text `json:"jobs"`
	RunnerSet Text `json:"runner_set"`
	Name      Text `json:"name"`
	// Waiting is not there if the jobs provider does not know it yet, or not anymore.
	Waiting *int `json:"waiting,omitempty"`
	Running int  `json:"running"`
	// Connected is not there if the jobs provider does not tell, or does not serve it.
	Connected     *bool     `json:"connected,omitempty"`
	AnsweredAt    time.Time `json:"answered_at,omitzero"`
	FailingSince  time.Time `json:"failing_since,omitzero"`
	Error         Text      `json:"error,omitempty"`
	NextAttemptAt time.Time `json:"next_attempt_at,omitzero"`
}

// The states of a machine that the text treats in another way than the others. Each may
// have a queue that is not known.
const (
	StateChecking  = "checking"
	StateStarting  = "starting"
	StateRunning   = "running"
	StateUncertain = "uncertain"
)

// Machine is a machine that exists or may exist.
type Machine struct {
	Name    Text `json:"name"`
	Compute Text `json:"compute"`
	// Jobs and RunnerSet are not there if the machine belongs to no runner set.
	Jobs      Text `json:"jobs,omitempty"`
	RunnerSet Text `json:"runner_set,omitempty"`
	// Queue is not there if the machine has none, or if it is not certain.
	Queue     Text      `json:"queue,omitempty"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	Error     Text      `json:"error,omitempty"`
}

// Problem is something that an operator should know. The code is for programs, and the
// text can change at any time.
type Problem struct {
	Code string   `json:"code"`
	Text Sentence `json:"text"`
}

// SetLabel returns a function for the name of a runner set, which has the name of its jobs
// provider only if there are several.
func (s *Status) SetLabel() func(jobs, name Text) string {
	known := map[Text]bool{}
	for _, set := range s.RunnerSets {
		known[set.Jobs] = true
	}
	for _, m := range s.Machines {
		if m.Jobs != "" { // It can belong to one that was removed.
			known[m.Jobs] = true
		}
	}
	return func(jobs, name Text) string {
		if len(known) > 1 {
			return jobs.String() + "/" + name.String()
		}
		return name.String()
	}
}

const (
	// maxText is how many characters a Text has at most.
	maxText = 300
	// maxSentence is how many a Sentence has at most, which no problem reaches. The longest
	// one is about queues that cannot get jobs. It has ten texts: the names of three queues,
	// each with its jobs provider and its runner set, and the failure. With the words around
	// them, these are about 3100 characters. Quotation marks can double the length of a name,
	// but a problem with a name in them has only three other texts at most.
	maxSentence = 4000
)

// Text is a text that came from somewhere else, such as a name or an error. Whatever it
// has, it is one line of limited length that cannot control a terminal, both for the one
// who sends it and for the one who reads it.
type Text string

// String returns the text in its safe form.
func (t Text) String() string { return oneLine(string(t), maxText) }

// MarshalJSON implements json.Marshaler.
func (t Text) MarshalJSON() ([]byte, error) { return json.Marshal(t.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (t *Text) UnmarshalJSON(data []byte) error { return readLine(data, t) }

// Sentence is what onejob says with texts in it. It is as safe as a Text, but longer. The
// one who makes it puts each part in as a Text, so that a long part only loses its own
// middle. The limit of the sentence protects the one who reads it.
type Sentence string

// String returns the sentence in its safe form.
func (s Sentence) String() string { return oneLine(string(s), maxSentence) }

// MarshalJSON implements json.Marshaler.
func (s Sentence) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (s *Sentence) UnmarshalJSON(data []byte) error { return readLine(data, s) }

// oneLine returns a text in its safe form, with so many characters at most.
func oneLine(text string, limit int) string {
	clean := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) { // This includes bytes that are not UTF-8.
			return utf8.RuneError
		}
		return r
	}, text)
	runes := []rune(clean)
	if len(runes) <= limit {
		return clean
	}
	// Errors begin with what failed and end with the cause, so the middle goes.
	end := limit / 2
	return string(runes[:limit-end-1]) + "…" + string(runes[len(runes)-end:])
}

// readLine reads JSON into a text in its safe form.
func readLine[T interface {
	~string
	String() string
}](data []byte, into *T) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	*into = T(T(text).String())
	return nil
}
