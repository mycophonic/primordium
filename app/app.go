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

package app

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/forkcloser/go-xhttp"

	"github.com/mycophonic/primordium/app/logger"
	"github.com/mycophonic/primordium/app/reporter"
	"github.com/mycophonic/primordium/app/shutdown"
	"github.com/mycophonic/primordium/filesystem"
	"github.com/mycophonic/primordium/store"
	"github.com/mycophonic/primordium/system/rlimit"
)

// Options names the program and sets its crash reporting. Name decides its
// directories and must be set; Version and Environment tag its crash reports;
// DSN is where they go, and an empty one disables crash collection. PII lets
// the reports carry user and request data; TracesSampleRate is the share of
// transactions traced, and zero traces none.
//
// HTTP is the posture of http.DefaultTransport, which Main replaces: every
// client that names no transport of its own goes through it, a dependency's
// included. The zero value is xhttp's strictest, and a server that cannot
// meet it is not reached: whatever is weaker is named here, for the whole
// process, or on a transport of that client's own.
//
// ReporterHTTP is the posture the crash reports are sent under, on a
// transport of the reporter's own: HTTP is not theirs. Its zero value is
// xhttp's strictest as well, so a program names what the server of its DSN
// takes, and a report that could not be sent, or that the server refused, is
// a warning in the log.
type Options struct {
	Name             string
	Version          string
	Environment      string
	DSN              string
	PII              bool
	TracesSampleRate float64
	HTTP             xhttp.Config
	ReporterHTTP     xhttp.Config
}

// Main sets the process up under opts and runs run with a context a shutdown
// signal cancels. When run returns, the shutdown handlers run and the process
// exits: with the shutdown.ExitError run returned or wrapped, 0 on nil, 1 on any
// other error or a panic. Main never returns. It panics as xhttp.NewTransport
// does, on an HTTP or a ReporterHTTP posture that cannot hold. A program whose command library exits by
// itself, as urfave/cli does through its OsExiter, points that exit at
// shutdown.Exit, so that the handlers run first.
func Main(opts *Options, run func(ctx context.Context) error) {
	shutdown.Run(setUp(context.Background(), opts), run)
}

// setUp is Main before run: the locations, the logger, the network defaults,
// the reporter, the file limit, the handlers, and the context.
func setUp(ctx context.Context, opts *Options) context.Context {
	if opts.Name == "" {
		panic("app.Main: Options.Name must not be empty")
	}

	// Locations first: everything after may log or write under the name.
	filesystem.Initialize(opts.Name)

	debug := logger.SetDefaultsForLogger(ctx)

	//nolint:reassign // Main's contract: it installs the process-wide default transport
	http.DefaultTransport = xhttp.NewTransport(opts.HTTP)

	// Made for its panic, with a DSN or without: a posture that cannot hold
	// stops every start, and not only the first one that has a DSN.
	_ = xhttp.NewTransport(opts.ReporterHTTP)

	if opts.DSN != "" {
		if err := reporter.Initialize(&reporter.Config{
			DSN:              opts.DSN,
			Debug:            debug,
			PII:              opts.PII,
			Release:          opts.Version,
			Environment:      opts.Environment,
			TracesSampleRate: opts.TracesSampleRate,
			HTTP:             opts.ReporterHTTP,
		}); err != nil {
			slog.ErrorContext(ctx, "failed to initialize reporter", "err", err)
		}
	} else {
		slog.WarnContext(ctx, "dsn not provided: crash collection disabled")
	}

	rlimit.RaiseNoFileLimit()

	// Reverse order: the reporter flushes last, after the stores have closed
	// and logged whatever closing them raised.
	shutdown.Register(reporter.Shutdown)
	shutdown.Register(store.Shutdown)

	return shutdown.SetDefaults(ctx)
}
