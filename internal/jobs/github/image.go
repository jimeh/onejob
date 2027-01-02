package github

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jimeh/onejob/internal/age"
	"github.com/jimeh/onejob/internal/jobs"
)

const (
	// maxImageAge is how old an image can be without a warning. GitHub gives no jobs to a
	// runner that was not updated within 63 days of a new version, so this leaves a month.
	maxImageAge = 30 * 24 * time.Hour
	// imageWarnInterval is the time between two warnings in the log about the same image of
	// a runner set.
	imageWarnInterval = 24 * time.Hour
)

// firstImage is older than every image with such a runner. An earlier time is what a
// reproducible build has in place of the real one, mostly in 1970 or 1980.
var firstImage = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// pulledImage is what a new machine said about the image that it pulled.
type pulledImage struct {
	// created is when the image was made, or zero if that is not known.
	created time.Time
	// observed is when the machine became ready.
	observed time.Time
	// warned is when the log last had a warning about the image, or zero if it never had.
	warned time.Time
}

// age returns how old the image was when it was observed. Nothing is known about it since,
// so this does not grow.
func (i pulledImage) age() time.Duration { return i.observed.Sub(i.created) }

func (i pulledImage) old() bool { return !i.created.IsZero() && i.age() > maxImageAge }

var _ jobs.NoteReader = (*Provider)(nil)

// ReadNote implements jobs.NoteReader. The note is when the image of the machine was made.
func (p *Provider) ReadNote(runnerSet, note string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	name, ok := p.images[runnerSet]
	if !ok {
		return
	}
	now := time.Now()
	image := pulledImage{created: readCreated(note, now), observed: now, warned: p.pulled[runnerSet].warned}
	if image.old() && (image.warned.IsZero() || now.Sub(image.warned) >= imageWarnInterval) {
		image.warned = now
		p.log.Warn("the image of a runner set is old, and GitHub gives no jobs to runners "+
			"without updates for 63 days: use a newer image",
			"runner_set", runnerSet, "image", name, "created", image.created, "age", age.Text(image.age()))
	}
	p.pulled[runnerSet] = image
}

// readCreated returns the time in a note of the setup script. It is zero if the note has
// anything else, or a time that cannot be right.
func readCreated(note string, now time.Time) time.Time {
	created, err := time.Parse(time.RFC3339, strings.TrimSuffix(note, "\n"))
	if err != nil || created.Before(firstImage) || created.After(now) {
		return time.Time{}
	}
	return created
}

// oldImages returns a problem for each runner set whose last image was old. It needs the
// lock.
//
// The status cuts a text with more than 300 characters in its middle. Each name is therefore
// cut on its own here, to what the other words leave, which are up to 162 characters. An
// image with a digest still fits.
func (p *Provider) oldImages(now time.Time) []string {
	var problems []string
	for _, set := range slices.Sorted(maps.Keys(p.pulled)) {
		image := p.pulled[set]
		if !image.old() {
			continue
		}
		problems = append(problems, fmt.Sprintf("runner set %s: image %s was %s old when a new machine pulled it %s ago; "+
			"GitHub gives no jobs to runners without updates for 63 days, so use a newer image",
			quote(set, 28), quote(p.images[set], 110), age.Text(image.age()), age.Text(now.Sub(image.observed))))
	}
	return problems
}

// quote returns a name in quotation marks. If that has more than limit characters, which must
// be even, it loses its middle.
func quote(name string, limit int) string {
	quoted := []rune(strconv.Quote(name))
	if len(quoted) <= limit {
		return string(quoted)
	}
	return string(quoted[:limit/2-1]) + "…" + string(quoted[len(quoted)-limit/2:])
}
