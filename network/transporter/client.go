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
	"net/http"
	"time"

	"github.com/forkcloser/go-xhttp"
	"github.com/forkcloser/go-xhttp/limit"
	"github.com/forkcloser/go-xhttp/retry"
)

// Options is what a client is made of. The zero value is xhttp's strictest
// posture, each request sent once, and no limit.
type Options struct {
	// HTTP is the posture of the client's transport.
	HTTP xhttp.Config
	// Retry is which requests are sent again, how many times, and after
	// what wait.
	Retry retry.Options
	// Parallelism is how many requests at most the client carries at once,
	// each through all of its attempts and until its response's body is
	// done: limit.Parallel's count. Zero is no limit.
	Parallelism int
	// Interval is the least time between two sendings, a retry counting as
	// one: limit.Spaced's interval. A server that allows 100 requests a
	// minute is asked with time.Minute/100. Zero is no limit.
	Interval time.Duration
}

// NewClient returns a client under opts, with a transport and a connection
// pool of its own. It follows at most ten redirects, as xhttp.NewClient's
// does. It panics as xhttp.NewTransport, retry.NewTransport, limit.Parallel
// and limit.Spaced do: on a negative Parallelism or Interval among others.
func NewClient(opts Options) *http.Client {
	client := xhttp.NewClient(opts.HTTP)

	// The pace under the retries and the places around them: the package
	// doc says why each counts where it does.
	transport := limit.Spaced(client.Transport, opts.Interval)
	transport = retry.NewTransport(transport, opts.Retry)
	client.Transport = limit.Parallel(transport, opts.Parallelism)

	return client
}
