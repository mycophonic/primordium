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

package reporter

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sync/atomic"

	"github.com/forkcloser/go-xhttp"
	"github.com/getsentry/sentry-go"

	"github.com/mycophonic/primordium/app/logger"
	"github.com/mycophonic/primordium/fault"
)

// Config is what Initialize needs: the DSN events go to; Debug for Sentry's
// own logging; PII to let events carry user and request data; Release and
// Environment to tag them; TracesSampleRate, the share of transactions traced,
// zero tracing none.
//
// HTTP is the posture events are sent under, on a transport of the
// reporter's own: http.DefaultTransport carries none of them. The zero value
// is xhttp's strictest, and a server that cannot meet it is sent nothing:
// what the DSN's server takes is named here. What the reporter could not
// send, and what its server refused with a status of 400 or more, is a
// warning on the default logger, one for each request: an event, or Sentry's
// own count of the events it dropped, which follows them.
type Config struct {
	DSN              string
	Debug            bool
	PII              bool
	Release          string
	Environment      string
	TracesSampleRate float64
	HTTP             xhttp.Config
}

//nolint:gochecknoglobals // the process's one reporter
var initialized atomic.Bool

type (
	// EventID is a hexadecimal string representing a unique uuid4 for an Event.
	// An EventID must be 32 characters long, lowercase and not have any dashes.
	EventID = sentry.EventID
	// Event is the fundamental data structure that is sent to our reporter.
	Event = sentry.Event
)

// Initialize configures Sentry and routes the default logger into it: records
// at ERROR and above become events, lower ones breadcrumbs on the next event,
// while the console keeps every record. Once per process: a second call wraps
// the logger again and every error is reported twice. It panics as
// xhttp.NewTransport does, on a posture that cannot hold.
func Initialize(conf *Config) error {
	client := xhttp.NewClient(conf.HTTP)
	client.Transport = &telling{base: client.Transport}

	err := sentry.Init(sentry.ClientOptions{
		Dsn:   conf.DSN,
		Debug: conf.Debug,
		// SendDefaultPII maps conf.PII one-to-one. Its successor, DataCollection,
		// is granular (user info, cookies, headers, bodies) — choosing what PII
		// means for this reporter is a design decision, not a linter fix.
		SendDefaultPII:   conf.PII, //nolint:staticcheck // SA1019: see above
		AttachStacktrace: true,
		EnableTracing:    conf.TracesSampleRate > 0,
		Environment:      conf.Environment,
		Release:          conf.Release,
		TracesSampleRate: conf.TracesSampleRate,
		HTTPClient:       client,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", fault.ErrSystemFailure, err)
	}

	initialized.Store(true)

	// After Init: the handler captures through the client Init creates. The
	// handler it wraps must not be slog's built-in one: SetDefault routes the
	// log package into the new default, and the built-in handler writes back
	// through the log package, under the same lock, so a log.Print would
	// deadlock on itself. With nothing installed yet, logger's defaults go first.
	if reflect.TypeOf(slog.Default().Handler()).String() == "*slog.defaultHandler" {
		logger.SetDefaultsForLogger(context.Background())
	}

	slog.SetDefault(slog.New(newSentryHandler(slog.Default().Handler())))

	slog.Info("sentry reporter configured")

	return nil
}

// telling is the reporter's transport: it says of what could not be sent and
// of what the server refused, which Sentry's client drops without a word.
type telling struct {
	base http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *telling) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)

	// Warnings, never errors: an ERROR record is an event, which would fail
	// in its turn, and be logged, without end.
	switch {
	case err != nil:
		slog.WarnContext(req.Context(), "the reporter could not send to its server", "host", req.URL.Host, "err", err)
	case resp.StatusCode >= http.StatusBadRequest:
		slog.WarnContext(req.Context(), "the reporter's server refused what it was sent",
			"host", req.URL.Host, "status", resp.StatusCode)
	}

	return resp, err //nolint:wrapcheck // the base's own error, unchanged
}

// CaptureException captures an error.
func CaptureException(err error) *EventID {
	return sentry.CaptureException(err)
}

// CaptureMessage captures a message.
func CaptureMessage(msg string) *EventID {
	return sentry.CaptureMessage(msg)
}

// CaptureEvent captures a structured event.
func CaptureEvent(e *Event) *EventID {
	return sentry.CaptureEvent(e)
}

// Shutdown delivers the events still buffered, with two seconds to do so;
// before Initialize there is nothing to deliver and nothing to say.
func Shutdown() {
	if !initialized.Load() {
		return
	}

	if !sentry.Flush(flushTimeout) {
		slog.Warn("sentry flush incomplete: some events may not have been delivered")
	}
}
