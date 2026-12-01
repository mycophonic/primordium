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
	"fmt"
	"net/http"
	"time"

	"github.com/forkcloser/go-xhttp"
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
	// each through all of its attempts. Zero is no limit.
	Parallelism int
	// MaxPerSecond is how many requests at most the client sends in any
	// second, a retry counting as one. No two leave closer than a second
	// over MaxPerSecond: an idle stretch buys no burst, and a request that
	// leaves late does not bring the next one closer. Zero is no limit.
	MaxPerSecond int
}

// NewClient returns a client under opts, with a transport and a connection
// pool of its own. It follows at most ten redirects, as xhttp.NewClient's
// does. It panics as xhttp.NewTransport and retry.NewTransport do, and on a
// negative Parallelism or MaxPerSecond: a count below zero has no meaning to
// give.
func NewClient(opts Options) *http.Client {
	if opts.Parallelism < 0 || opts.MaxPerSecond < 0 {
		panic(fmt.Sprintf(
			"transporter: NewClient needs limits that are not negative, and was given Parallelism %d, MaxPerSecond %d",
			opts.Parallelism, opts.MaxPerSecond,
		))
	}

	client := xhttp.NewClient(opts.HTTP)

	// The rate under the retries and the places around them: the package
	// doc says why each counts where it does.
	transport := client.Transport

	if opts.MaxPerSecond > 0 {
		// A rate past one a nanosecond is one a nanosecond.
		transport = &paced{
			base:     transport,
			interval: max(time.Second/time.Duration(opts.MaxPerSecond), time.Nanosecond),
		}
	}

	transport = retry.NewTransport(transport, opts.Retry)

	if opts.Parallelism > 0 {
		transport = &parallel{base: transport, places: make(chan struct{}, opts.Parallelism)}
	}

	client.Transport = transport

	return client
}
