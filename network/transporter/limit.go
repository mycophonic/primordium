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

package transporter

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// parallel carries at most cap(places) requests at once through base.
type parallel struct {
	base   http.RoundTripper
	places chan struct{}
}

func (p *parallel) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case p.places <- struct{}{}:
	case <-req.Context().Done():
		return nil, unsent(req)
	}

	defer func() { <-p.places }()

	return p.base.RoundTrip(req) //nolint:wrapcheck // base's answer, as it gave it
}

func (p *parallel) CloseIdleConnections() {
	closeIdleConnections(p.base)
}

// paced sends requests through base an interval apart at least. The next
// slot is computed from the clock: nothing runs between two requests, so
// there is nothing to start and nothing a CloseIdleConnections could stop.
type paced struct {
	base     http.RoundTripper
	interval time.Duration

	mu   sync.Mutex
	next time.Time // the earliest the next request may go
}

func (p *paced) RoundTrip(req *http.Request) (*http.Response, error) {
	for {
		wait := p.take()
		if wait <= 0 {
			break
		}

		timer := time.NewTimer(wait)

		select {
		case <-timer.C:
		case <-req.Context().Done():
			timer.Stop()

			return nil, unsent(req)
		}
	}

	return p.base.RoundTrip(req) //nolint:wrapcheck // base's answer, as it gave it
}

func (p *paced) CloseIdleConnections() {
	closeIdleConnections(p.base)
}

// take gives the caller the slot when its time has come, and returns zero;
// before that it takes nothing and returns how long until then. A slot is
// never held for a caller that waits: one that leaves, its context done,
// leaves nothing behind for the others to wait on.
func (p *paced) take() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	if wait := p.next.Sub(now); wait > 0 {
		return wait
	}

	// From now, not from the slot's own time: a slot that is taken late
	// would bring the next one closer than the interval.
	p.next = now.Add(p.interval)

	return 0
}

// unsent is the error of a request whose context was done before base was
// given it. An http.RoundTripper closes the body of every request it is
// given, the ones it fails included, and base never saw this one.
func unsent(req *http.Request) error {
	if req.Body != nil {
		_ = req.Body.Close()
	}

	return context.Cause(req.Context()) //nolint:wrapcheck // the caller's own cause, as the caller gave it
}

func closeIdleConnections(base http.RoundTripper) {
	if closer, ok := base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}
