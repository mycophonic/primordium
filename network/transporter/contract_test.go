/*
   Copyright Mycophonic.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package transporter_test

// The contract, from the package's documentation:
//   - the posture is xhttp's, the one Options.HTTP names and the strictest
//     when it names none; the retries are xhttp/retry's, as Options.Retry
//     says; a response comes back whatever its status, and at most ten
//     redirects are followed;
//   - Parallelism counts around the retries: a request holds its place
//     through every attempt and every wait between two;
//   - MaxPerSecond counts under them: every sending is spaced, a retry as a
//     first attempt, and no two leave closer than the rate allows, after an
//     idle stretch or after one that left late;
//   - a request that gives up waiting for either fails with its context's
//     cause, was not sent, has its body closed, and leaves nothing behind;
//   - the client's connections are its own, and closing the idle ones leaves
//     it as usable as before;
//   - a negative limit panics, and no other value breaks the client.
//
// What xhttp and xhttp/retry do with a request is their contract, held by
// their tests: here only that the client is made of them.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/forkcloser/go-xhttp"
	"github.com/forkcloser/go-xhttp/retry"
	"gotest.tools/v3/assert"

	"github.com/mycophonic/primordium/network/transporter"
)

// backend is an HTTP test server recording when each request arrived, and
// for what path.
type backend struct {
	url   string
	calls atomic.Int32

	mu       sync.Mutex
	arrivals []time.Time
	paths    []string
}

// newBackend serves handler, which is given the 1-based number of the call.
func newBackend(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, call int32)) *backend {
	t.Helper()

	back := &backend{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		back.mu.Lock()
		back.arrivals = append(back.arrivals, time.Now())
		back.paths = append(back.paths, r.URL.Path)
		back.mu.Unlock()

		handler(w, r, back.calls.Add(1))
	}))
	t.Cleanup(srv.Close)

	back.url = srv.URL

	return back
}

// span is the time between the first arrival and the last.
func (b *backend) span() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.arrivals[len(b.arrivals)-1].Sub(b.arrivals[0])
}

func (b *backend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return append([]string{}, b.paths...)
}

func status(code int) func(http.ResponseWriter, *http.Request, int32) {
	return func(w http.ResponseWriter, _ *http.Request, _ int32) {
		w.WriteHeader(code)
	}
}

// local is the posture of a client of a test server: cleartext, and no proxy
// whatever the environment names.
func local() xhttp.Config {
	return xhttp.Config{Cleartext: true, Proxy: http.ProxyURL(nil)}
}

// quick is retries that do not wait.
func quick(retries int) retry.Options {
	return retry.Options{Retries: retries, Backoff: time.Millisecond, MaxBackoff: time.Millisecond}
}

func newClient(t *testing.T, opts transporter.Options) *http.Client {
	t.Helper()

	client := transporter.NewClient(opts)
	t.Cleanup(client.CloseIdleConnections)

	return client
}

func get(ctx context.Context, t *testing.T, client *http.Client, url string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	assert.NilError(t, err)

	return client.Do(req)
}

// answered does a GET that must be answered, and returns the status.
func answered(ctx context.Context, t *testing.T, client *http.Client, url string) int {
	t.Helper()

	resp, err := get(ctx, t, client, url)
	assert.NilError(t, err)

	_, err = io.Copy(io.Discard, resp.Body)
	assert.NilError(t, err)
	assert.NilError(t, resp.Body.Close())

	return resp.StatusCode
}

// --- Made of xhttp ---

// TestZeroOptionsAreTheStrictestPosture: a client that names no posture
// sends nothing in cleartext.
func TestZeroOptionsAreTheStrictestPosture(t *testing.T) {
	t.Parallel()

	back := newBackend(t, status(http.StatusOK))

	resp, err := get(t.Context(), t, newClient(t, transporter.Options{}), back.url)
	if resp != nil {
		assert.Check(t, resp.Body.Close())
	}

	assert.Assert(t, errors.Is(err, xhttp.ErrCleartext), "got %v", err)
	assert.Equal(t, back.calls.Load(), int32(0))
}

// TestPostureIsTheOneNamed: the roots Options.HTTP names are the ones
// trusted, under the strictest TLS level, and without them the server is
// not.
func TestPostureIsTheOneNamed(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	trusting := newClient(t, transporter.Options{HTTP: xhttp.Config{Roots: roots, Proxy: http.ProxyURL(nil)}})
	assert.Equal(t, answered(t.Context(), t, trusting, srv.URL), http.StatusNoContent)

	resp, err := get(t.Context(), t, newClient(t, transporter.Options{
		HTTP: xhttp.Config{Proxy: http.ProxyURL(nil)},
	}), srv.URL)
	if resp != nil {
		assert.Check(t, resp.Body.Close())
	}

	_, untrusted := errors.AsType[*tls.CertificateVerificationError](err)
	assert.Assert(t, untrusted, "got %v", err)
}

// TestRetriesAreTheOnesNamed: a 503 is asked again as Options.Retry says,
// and comes back as a response, never an error, when it is not.
func TestRetriesAreTheOnesNamed(t *testing.T) {
	t.Parallel()

	once := func(w http.ResponseWriter, _ *http.Request, call int32) {
		if call == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		w.WriteHeader(http.StatusOK)
	}

	t.Run("none", func(t *testing.T) {
		t.Parallel()

		back := newBackend(t, once)
		client := newClient(t, transporter.Options{HTTP: local()})

		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusServiceUnavailable)
		assert.Equal(t, back.calls.Load(), int32(1))
	})

	t.Run("one", func(t *testing.T) {
		t.Parallel()

		back := newBackend(t, once)
		client := newClient(t, transporter.Options{HTTP: local(), Retry: quick(1)})

		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusOK)
		assert.Equal(t, back.calls.Load(), int32(2))
	})

	t.Run("outlasted", func(t *testing.T) {
		t.Parallel()

		back := newBackend(t, status(http.StatusServiceUnavailable))
		client := newClient(t, transporter.Options{HTTP: local(), Retry: quick(2)})

		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusServiceUnavailable)
		assert.Equal(t, back.calls.Load(), int32(3))
	})
}

// TestRedirectsAreLimited: the client follows ten redirects, and the
// eleventh is xhttp.ErrRedirect.
func TestRedirectsAreLimited(t *testing.T) {
	t.Parallel()

	back := newBackend(t, func(w http.ResponseWriter, r *http.Request, call int32) {
		http.Redirect(w, r, "/"+strconv.Itoa(int(call)), http.StatusFound)
	})

	resp, err := get(t.Context(), t, newClient(t, transporter.Options{HTTP: local()}), back.url)
	if resp != nil {
		assert.Check(t, resp.Body.Close())
	}

	assert.Assert(t, errors.Is(err, xhttp.ErrRedirect), "got %v", err)
	assert.Equal(t, back.calls.Load(), int32(11))
}

// --- Parallelism ---

func TestParallelismIsHeld(t *testing.T) {
	t.Parallel()

	var (
		inflight    atomic.Int32
		maxInflight atomic.Int32
	)

	const parallelism = 2

	back := newBackend(t, func(w http.ResponseWriter, _ *http.Request, _ int32) {
		current := inflight.Add(1)

		for {
			old := maxInflight.Load()
			if current <= old || maxInflight.CompareAndSwap(old, current) {
				break
			}
		}

		time.Sleep(50 * time.Millisecond) // Hold the place.
		inflight.Add(-1)

		w.WriteHeader(http.StatusOK)
	})
	client := newClient(t, transporter.Options{HTTP: local(), Parallelism: parallelism})

	var wg sync.WaitGroup

	for range 10 {
		wg.Go(func() {
			resp, err := get(t.Context(), t, client, back.url)
			if err != nil {
				t.Errorf("request: %v", err)

				return
			}

			assert.Check(t, resp.Body.Close())
		})
	}

	wg.Wait()

	assert.Assert(t, maxInflight.Load() <= int32(parallelism),
		"max inflight %d exceeded parallelism %d", maxInflight.Load(), parallelism)
	assert.Assert(t, maxInflight.Load() > 1,
		"expected concurrent requests, got max inflight %d", maxInflight.Load())
}

// TestAPlaceIsHeldThroughTheRetries: with one place, a request that is being
// retried keeps it; another, made while it waits to be sent again, goes only
// once the first has had its last attempt.
func TestAPlaceIsHeldThroughTheRetries(t *testing.T) {
	t.Parallel()

	first := make(chan struct{})

	back := newBackend(t, func(w http.ResponseWriter, r *http.Request, call int32) {
		if call == 1 {
			close(first)
		}

		if r.URL.Path == "/failing" {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		w.WriteHeader(http.StatusOK)
	})
	client := newClient(t, transporter.Options{
		HTTP:        local(),
		Parallelism: 1,
		Retry:       retry.Options{Retries: 2, Backoff: 100 * time.Millisecond, MaxBackoff: 100 * time.Millisecond},
	})

	var wg sync.WaitGroup

	wg.Go(func() {
		assert.Check(t, answered(t.Context(), t, client, back.url+"/failing") == http.StatusServiceUnavailable)
	})

	// The second is made during the first's wait before its first retry.
	<-first

	wg.Go(func() {
		assert.Check(t, answered(t.Context(), t, client, back.url+"/fine") == http.StatusOK)
	})

	wg.Wait()

	assert.DeepEqual(t, back.seen(), []string{"/failing", "/failing", "/failing", "/fine"})
}

// --- Rate ---

func TestRequestsAreSpaced(t *testing.T) {
	t.Parallel()

	const (
		perSecond = 10
		requests  = 6
	)

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, transporter.Options{HTTP: local(), MaxPerSecond: perSecond})

	start := time.Now()

	for range requests {
		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusOK)
	}

	// Not much longer overall, or the client is slower than the rate it was
	// given.
	const interval = time.Second / perSecond

	assert.Assert(t, back.span() >= interval*(requests-1)*85/100,
		"%d arrivals %v apart spanned %v", requests, interval, back.span())
	assert.Assert(t, time.Since(start) <= interval*(requests-1)*3,
		"%d requests at %d a second took %v", requests, perSecond, time.Since(start))
}

// TestEveryAttemptIsSpaced: a retry is a sending as the first attempt is, so
// a request whose retries do not wait is still sent at the rate.
func TestEveryAttemptIsSpaced(t *testing.T) {
	t.Parallel()

	const (
		perSecond = 10
		retries   = 3
	)

	back := newBackend(t, status(http.StatusServiceUnavailable))
	client := newClient(t, transporter.Options{HTTP: local(), MaxPerSecond: perSecond, Retry: quick(retries)})

	assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusServiceUnavailable)
	assert.Equal(t, back.calls.Load(), int32(retries+1))

	const interval = time.Second / perSecond

	assert.Assert(t, back.span() >= interval*retries*85/100,
		"%d attempts %v apart spanned %v", retries+1, interval, back.span())
}

// TestALateRequestBringsNoneCloser: a request that leaves after its slot's
// time, by less than an interval or by more, is followed no sooner than an
// interval later. Two that are made at once after such a wait are not two in
// one interval.
func TestALateRequestBringsNoneCloser(t *testing.T) {
	t.Parallel()

	const (
		perSecond = 10
		interval  = time.Second / perSecond
	)

	for _, idle := range []time.Duration{interval * 19 / 10, interval * 5} {
		back := newBackend(t, status(http.StatusOK))
		client := newClient(t, transporter.Options{HTTP: local(), MaxPerSecond: perSecond})

		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusOK)

		time.Sleep(idle)

		var pair sync.WaitGroup

		for range 2 {
			pair.Go(func() {
				assert.Check(t, answered(t.Context(), t, client, back.url) == http.StatusOK)
			})
		}

		pair.Wait()

		back.mu.Lock()
		apart := back.arrivals[2].Sub(back.arrivals[1])
		back.mu.Unlock()

		assert.Assert(t, apart >= interval*85/100,
			"after %v idle, two requests made at once arrived %v apart, at one every %v", idle, apart, interval)
	}
}

// TestAbandonedWaitsHoldNoSlot: requests that give up waiting for the rate
// leave nothing behind them: the next request goes at the rate's pace, not
// after a slot for each of them.
func TestAbandonedWaitsHoldNoSlot(t *testing.T) {
	t.Parallel()

	const (
		perSecond = 10
		waiters   = 100
	)

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, transporter.Options{HTTP: local(), MaxPerSecond: perSecond})

	abandoned, cancel := context.WithCancel(t.Context())

	var left sync.WaitGroup

	for range waiters {
		left.Go(func() {
			resp, err := get(abandoned, t, client, back.url)
			if err == nil {
				_ = resp.Body.Close()
			}
		})
	}

	time.Sleep(250 * time.Millisecond)
	cancel()
	left.Wait()

	// A slot kept for each of the hundred would be ten seconds.
	ctx, done := context.WithTimeout(t.Context(), 2*time.Second)
	defer done()

	assert.Equal(t, answered(ctx, t, client, back.url), http.StatusOK)
}

// --- A wait that is given up ---

// errHadEnough is the cause a caller gives its context.
var errHadEnough = errors.New("the caller had enough")

// closing is a request body that says when it was closed.
type closing struct {
	io.Reader

	closed atomic.Bool
}

func (c *closing) Close() error {
	c.closed.Store(true)

	return nil
}

// givenUp makes a POST under a context that ends with cause before the client
// can send it, and checks what the contract says of it.
func givenUp(t *testing.T, client *http.Client, back *backend, sent int32) {
	t.Helper()

	ctx, cancel := context.WithTimeoutCause(t.Context(), 100*time.Millisecond, errHadEnough)
	defer cancel()

	body := &closing{Reader: strings.NewReader("content")}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, back.url, body)
	assert.NilError(t, err)

	resp, err := client.Do(req)
	if resp != nil {
		assert.Check(t, resp.Body.Close())
	}

	assert.Assert(t, errors.Is(err, errHadEnough), "got %v", err)
	assert.Assert(t, body.closed.Load(), "the body of a request that was not sent stayed open")
	assert.Equal(t, back.calls.Load(), sent)
}

func TestAWaitForAPlaceIsGivenUp(t *testing.T) {
	t.Parallel()

	arrived := make(chan struct{}, 1)
	release := make(chan struct{})

	back := newBackend(t, func(_ http.ResponseWriter, _ *http.Request, _ int32) {
		arrived <- struct{}{}

		// Hold the only place until the test is over.
		<-release
	})
	client := newClient(t, transporter.Options{HTTP: local(), Parallelism: 1})

	var holder sync.WaitGroup

	// Whatever the checks below make of it, the place is let go, or the
	// server would wait on its handler for ever.
	defer func() {
		close(release)
		holder.Wait()
	}()

	holder.Go(func() {
		resp, err := get(t.Context(), t, client, back.url)
		if err == nil {
			assert.Check(t, resp.Body.Close())
		}
	})

	<-arrived

	givenUp(t, client, back, 1)
}

func TestAWaitForTheRateIsGivenUp(t *testing.T) {
	t.Parallel()

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, transporter.Options{HTTP: local(), MaxPerSecond: 1})

	// The first takes the slot there is; the next one is a second away.
	assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusOK)

	givenUp(t, client, back, 1)
}

// --- Connections ---

// reused does a GET and reports whether it went over a connection the client
// already had.
func reused(t *testing.T, client *http.Client, url string) bool {
	t.Helper()

	var info httptrace.GotConnInfo

	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(got httptrace.GotConnInfo) { info = got },
	})

	assert.Equal(t, answered(ctx, t, client, url), http.StatusOK)

	return info.Reused
}

// limited is options with every layer the client can have.
func limited() transporter.Options {
	return transporter.Options{HTTP: local(), Parallelism: 4, MaxPerSecond: 1000, Retry: quick(1)}
}

// TestCloseIdleConnectionsClosesThem: after CloseIdleConnections, through
// every layer the client has, the next request dials anew, and the client is
// as usable as before.
func TestCloseIdleConnectionsClosesThem(t *testing.T) {
	t.Parallel()

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, limited())

	assert.Assert(t, !reused(t, client, back.url), "a new client has no connection to reuse")
	assert.Assert(t, reused(t, client, back.url), "the second request did not reuse the first's connection")

	// Closing idle connections is not the end of an http.Client: a pool
	// manager or a test helper does it in the middle of one's life.
	client.CloseIdleConnections()

	assert.Assert(t, !reused(t, client, back.url), "the connection survived CloseIdleConnections")
	assert.Assert(t, reused(t, client, back.url), "the client no longer keeps its connections")
}

// TestConnectionsAreTheClients: another client closing its idle connections,
// or http.DefaultTransport closing its own (as every httptest.Server.Close
// does), leaves this client's open.
func TestConnectionsAreTheClients(t *testing.T) {
	t.Parallel()

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, limited())
	other := newClient(t, limited())

	assert.Assert(t, !reused(t, client, back.url), "a new client has no connection to reuse")
	assert.Assert(t, !reused(t, other, back.url), "a new client has no connection to reuse")

	other.CloseIdleConnections()
	http.DefaultClient.CloseIdleConnections()

	assert.Assert(t, reused(t, client, back.url), "another client closed this client's connection")
}

// --- Options ---

func TestNegativeLimitsPanic(t *testing.T) {
	t.Parallel()

	for _, opts := range []transporter.Options{{Parallelism: -1}, {MaxPerSecond: -1}} {
		func() {
			defer func() {
				assert.Assert(t, recover() != nil, "%+v made a client", opts)
			}()

			transporter.NewClient(opts)
		}()
	}
}

// TestBoundedOptions: every limit at its edges makes a client that answers a
// request; no value breaks it.
func TestBoundedOptions(t *testing.T) {
	t.Parallel()

	options := []transporter.Options{
		{},
		{Parallelism: 1},
		{Parallelism: 1000},
		{MaxPerSecond: 1},
		{MaxPerSecond: 1000},
		{MaxPerSecond: math.MaxInt},
		{Retry: quick(1)},
		{Parallelism: 2, MaxPerSecond: 50, Retry: quick(1)},
	}

	for i, opts := range options {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()

			opts.HTTP = local()

			back := newBackend(t, status(http.StatusOK))

			assert.Equal(t, answered(t.Context(), t, newClient(t, opts), back.url), http.StatusOK)
		})
	}
}
