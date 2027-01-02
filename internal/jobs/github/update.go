package github

import (
	"context"
	"crypto/rsa"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

// app is a GitHub App. Its key can change while clients of the library use it, because
// they ask for a new JWT before each request for a token.
type app struct {
	clientID string

	mu  sync.Mutex
	key *rsa.PrivateKey
	// changed is closed and replaced when the key changes.
	changed chan struct{}
}

var _ scaleset.JWTProvider = (*app)(nil)

// Token implements scaleset.JWTProvider.
func (a *app) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	signer := &scaleset.SignerJWTProvider{ClientID: a.clientID, Signer: a.key}
	a.mu.Unlock()
	return signer.Token(ctx)
}

// keyChanged returns a channel that is closed once the key is another one.
func (a *app) keyChanged() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.changed
}

// setKey returns false if the App has this key already.
func (a *app) setKey(key *rsa.PrivateKey) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.key.Equal(key) {
		return false
	}
	a.key = key
	close(a.changed)
	a.changed = make(chan struct{})
	return true
}

// Update takes over the settings of another provider, which must come from New and is not
// used for anything else. It can be called before, during and after Run, and returns at
// once. SetupScript and NewRunner follow the new settings from then on, and Run soon.
//
// Queues that are served before and after it keep their sessions, unless the client ID
// changes. RemoveRunner goes on to answer for what is not served anymore.
func (p *Provider) Update(next *Provider) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := next.settings
	if known := p.apps[s.app.clientID]; known == nil {
		p.apps[s.app.clientID] = s.app
	} else {
		if known.setKey(s.app.key) {
			p.allowQuestions(known)
		}
		s.app = known
	}
	for name := range s.images {
		p.offered[name] = true
	}
	for name, added := range next.scopes {
		if p.scopes[name] == nil {
			p.scopes[name] = added
		}
	}
	p.change(s, next.loaded)
}

// Retire makes the provider serve nothing. Run goes on, so that Update can undo it, and
// RemoveRunner goes on to answer.
func (p *Provider) Retire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.change(settings{app: p.app}, true)
}

// change replaces the settings. It needs the lock.
func (p *Provider) change(s settings, loaded bool) {
	if !strings.EqualFold(s.discover, p.discover) {
		// What is known about the repositories can be old when the same account is back, so
		// they need a new list in any case.
		for _, r := range p.scopes {
			r.missing = gone
		}
		p.loaded = loaded
	}
	if s.app != p.app || !strings.EqualFold(s.discover, p.discover) {
		p.listFailing, p.listFailure = time.Time{}, "" // It was about something else.
	}
	for set := range p.pulled {
		if p.images[set] != s.images[set] { // This includes a set that is gone.
			delete(p.pulled, set)
		}
	}
	p.settings = s
	p.serve()
	if p.interrupt != nil {
		p.interrupt()
	}
}

// allowQuestions lets RemoveRunner ask again at once in all scopes of an App that GitHub
// refused. It needs the lock.
func (p *Provider) allowQuestions(a *app) {
	for _, s := range p.scopes {
		if s.app == a {
			for _, q := range s.queues {
				q.retryAt, q.refusal = time.Time{}, nil
			}
		}
	}
}
