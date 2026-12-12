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
//   - Parallelism is xhttp/limit's count, around the retries: a request holds
//     its place through every attempt and every wait between two;
//   - Interval is xhttp/limit's interval, under them: every sending is
//     spaced, a retry as a first attempt;
//   - the client's connections are its own, and closing the idle ones leaves
//     it as usable as before;
//   - a negative limit panics, and no other value breaks the client.
//
// What xhttp, xhttp/retry and xhttp/limit do with a request is their
// contract, held by their tests: here only that the client is made of them,
// in the order the documentation says.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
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

// strictest is a TLS server the zero posture takes: one known by a P-521
// key, which is its own root. httptest's own certificate is on an RSA key
// of 2048 bits, which that posture refuses.
func strictest(t *testing.T) *httptest.Server {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	assert.NilError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "transporter's test server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	assert.NilError(t, err)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return srv
}

// TestPostureIsTheOneNamed: the roots Options.HTTP names are the ones
// trusted, under the strictest posture, and without them the server is not.
func TestPostureIsTheOneNamed(t *testing.T) {
	t.Parallel()

	srv := strictest(t)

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

// --- Pace ---

func TestRequestsAreSpaced(t *testing.T) {
	t.Parallel()

	const (
		interval = 100 * time.Millisecond
		requests = 6
	)

	back := newBackend(t, status(http.StatusOK))
	client := newClient(t, transporter.Options{HTTP: local(), Interval: interval})

	start := time.Now()

	for range requests {
		assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusOK)
	}

	// Not much longer overall, or the client is slower than the pace it was
	// given.
	assert.Assert(t, back.span() >= interval*(requests-1)*85/100,
		"%d arrivals %v apart spanned %v", requests, interval, back.span())
	assert.Assert(t, time.Since(start) <= interval*(requests-1)*3,
		"%d requests %v apart took %v", requests, interval, time.Since(start))
}

// TestEveryAttemptIsSpaced: a retry is a sending as the first attempt is, so
// a request whose retries do not wait is still sent at the pace.
func TestEveryAttemptIsSpaced(t *testing.T) {
	t.Parallel()

	const (
		interval = 100 * time.Millisecond
		retries  = 3
	)

	back := newBackend(t, status(http.StatusServiceUnavailable))
	client := newClient(t, transporter.Options{HTTP: local(), Interval: interval, Retry: quick(retries)})

	assert.Equal(t, answered(t.Context(), t, client, back.url), http.StatusServiceUnavailable)
	assert.Equal(t, back.calls.Load(), int32(retries+1))

	assert.Assert(t, back.span() >= interval*retries*85/100,
		"%d attempts %v apart spanned %v", retries+1, interval, back.span())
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
	return transporter.Options{HTTP: local(), Parallelism: 4, Interval: time.Millisecond, Retry: quick(1)}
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

	for _, opts := range []transporter.Options{{Parallelism: -1}, {Interval: -1}} {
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
		{Parallelism: math.MaxInt32},
		{Interval: 1},
		{Interval: time.Millisecond},
		{Interval: math.MaxInt64},
		{Retry: quick(1)},
		{Parallelism: 2, Interval: 20 * time.Millisecond, Retry: quick(1)},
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
