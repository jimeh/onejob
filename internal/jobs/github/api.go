package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

const (
	apiHost = "api.github.com"
	// placeholderInstallation is what requests for a token have in place of the ID of
	// an installation, until an installationFinder replaces it. The library wants an
	// ID that never changes, but the App can be installed again.
	placeholderInstallation = 1
	// maxInstallation limits how much is read of an answer about an installation.
	maxInstallation = 1 << 20
)

var tokenPath = fmt.Sprintf("/app/installations/%d/access_tokens", placeholderInstallation)

// apiAnswers makes the library take answers of api.github.com for plain text. Only the
// Actions service knows the runners. But the library looks for the exceptions of that
// service in each answer that it did not expect, unless it is plain text. One of them
// says that a runner does not exist, and its machine is then deleted.
//
// It belongs around an installationFinder, because GitHub can redirect a lookup.
type apiAnswers struct{ http.RoundTripper }

func (a apiAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, err := a.RoundTripper.RoundTrip(r)
	if err == nil && r.URL.Host == apiHost {
		answer.Header.Set("Content-Type", "text/plain")
	}
	return answer, err
}

// installationFinder sends each request for a token to the installation that the App
// has at that moment. It keeps nothing, so an App that was installed again works with
// the next token, and no queue waits for the lookup of another one.
//
// If the lookup fails, its answer is the answer to the request for the token. Both
// fail for the same reasons, so nothing else has to know that there are two.
type installationFinder struct {
	http.RoundTripper
	// path is where GitHub names the installation, such as /orgs/octo/installation.
	path string
	// login is the account that the configuration names. GitHub follows a repository
	// to its new owner, and that one must not be served.
	login string
	// body replaces that of the request if it is not empty. The library cannot ask
	// for a token with fewer rights.
	body string
}

func (f *installationFinder) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.Host != apiHost || r.URL.Path != tokenPath {
		return f.RoundTripper.RoundTrip(r)
	}
	id, answer, err := f.find(r)
	found := answer == nil && err == nil
	if r.Body != nil && (!found || f.body != "") {
		_ = r.Body.Close() // Nothing else will do it.
	}
	if !found {
		return answer, err
	}

	r = r.Clone(r.Context())
	r.URL.Path = fmt.Sprintf("/app/installations/%d/access_tokens", id)
	if f.body != "" {
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(f.body)), nil }
		r.Body, _ = r.GetBody()
		r.ContentLength = int64(len(f.body))
	}
	return f.RoundTripper.RoundTrip(r)
}

// find returns the ID of the installation, or the answer to give to a request for a
// token.
func (f *installationFinder) find(token *http.Request) (int64, *http.Response, error) {
	r, err := newRequest(token.Context(), http.MethodGet, f.path, token.Header.Get("Authorization"), "")
	if err != nil {
		return 0, nil, err
	}
	// This client follows redirects, which a repository with a new name has.
	answer, err := (&http.Client{Transport: f.RoundTripper}).Do(r)
	if err != nil {
		// The client of the request for the token puts the same around it again.
		if outer, ok := errors.AsType[*url.Error](err); ok {
			err = outer.Err
		}
		return 0, nil, err
	}
	// Another success must not count as the answer to the request for the token.
	if answer.StatusCode >= http.StatusMultipleChoices {
		return 0, answer, nil
	}
	defer answer.Body.Close() //nolint:errcheck // there is nothing left to do with it
	body, err := io.ReadAll(io.LimitReader(answer.Body, maxInstallation))
	if err != nil {
		return 0, nil, err
	}
	var installation struct {
		ID      int64
		Account struct{ Login string }
	}
	if json.Unmarshal(body, &installation) != nil || installation.ID <= 0 ||
		!strings.EqualFold(installation.Account.Login, f.login) {
		return 0, notFound(token), nil
	}
	return installation.ID, nil, nil
}

// notFound is the answer of GitHub if there is no installation.
func notFound(r *http.Request) *http.Response {
	return &http.Response{
		Status: "404 Not Found", StatusCode: http.StatusNotFound,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: http.NoBody, Request: r,
	}
}

// api sends requests to the API of GitHub that the library has nothing for. Errors
// can contain credentials, so each use needs call.
type api struct {
	client *http.Client // one with an installationFinder
	jwt    scaleset.JWTProvider
}

// token returns a token of the installation that only has some permissions, which are
// in JSON.
func (a api) token(ctx context.Context, permissions string) (string, error) {
	appToken, err := a.jwt.Token(ctx)
	if err != nil {
		return "", err
	}
	var answer struct{ Token string }
	err = a.request(ctx, http.MethodPost, tokenPath, appToken,
		`{"permissions":`+permissions+`}`, http.StatusCreated, &answer)
	if err == nil && answer.Token == "" {
		err = errors.New("there is no token")
	}
	return answer.Token, err
}

// request sends a request and decodes the answer.
func (a api) request(
	ctx context.Context, method, path, token, body string, status int, answer any,
) error {
	r, err := newRequest(ctx, method, path, "Bearer "+token, body)
	if err != nil {
		return err
	}
	response, err := a.client.Do(r)
	if err != nil {
		return err
	}
	defer response.Body.Close() //nolint:errcheck // there is nothing left to do with it
	if response.StatusCode != status {
		return refusal(response)
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

func newRequest(ctx context.Context, method, path, authorization, body string) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, method, "https://"+apiHost+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Accept", "application/vnd.github+json")
	r.Header.Set("Authorization", authorization)
	r.Header.Set("User-Agent", "onejob")
	return r, nil
}

// refusal returns the error for an answer with another status than expected. It
// recognizes rate limits like the library does.
func refusal(r *http.Response) error {
	after, spent := r.Header.Get("Retry-After"), r.Header.Get("X-RateLimit-Remaining") == "0"
	switch r.StatusCode {
	case http.StatusTooManyRequests:
	case http.StatusForbidden:
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if after == "" && !spent && !bytes.Contains(bytes.ToLower(body), []byte("secondary rate")) {
			return statusError(r.StatusCode)
		}
	default:
		return statusError(r.StatusCode)
	}
	limit := &scaleset.RateLimitError{StatusCode: r.StatusCode}
	if seconds, err := strconv.ParseUint(after, 10, 31); err == nil {
		limit.RetryAfter = time.Duration(seconds) * time.Second
	} else if reset, err := strconv.ParseInt(r.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && spent {
		limit.RetryAfter = max(0, time.Until(time.Unix(reset, 0)))
	}
	return limit
}
