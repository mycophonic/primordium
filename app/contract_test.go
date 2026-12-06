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

package app_test

// The contract, from app's docs:
//   - Main without a Name panics; with one, the directories carry the name,
//     the logger is installed, and no DSN is a warning, not a failure;
//   - run gets a context a shutdown signal cancels (shutdown's tests hold
//     that mechanism; here the context is live inside run); when run returns,
//     the handlers run and the process exits with the ExitError run asked for;
//   - http.DefaultTransport is under the posture Options.HTTP names, xhttp's
//     strictest when it names none;
//   - the crash reports are under the posture Options.ReporterHTTP names, and
//     not under Options.HTTP; one that could not be sent is a warning;
//   - a posture that cannot hold, either of the two, panics before run, the
//     reporter's with no DSN as well.
//
// Main installs process-wide defaults and exits, so each case is a child: this
// binary, told by PRIMORDIUM_APP_CHILD what to do.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/forkcloser/go-xhttp"

	"github.com/mycophonic/primordium/app"
	"github.com/mycophonic/primordium/app/shutdown"
	"github.com/mycophonic/primordium/filesystem/dirs"
)

const (
	childEnv = "PRIMORDIUM_APP_CHILD"
	dsnEnv   = "PRIMORDIUM_APP_DSN"
)

// local is the posture that reaches a local server: cleartext, and no proxy
// whatever the environment names.
func local() xhttp.Config {
	return xhttp.Config{Cleartext: true, Proxy: http.ProxyURL(nil)}
}

func TestMain(m *testing.M) {
	switch os.Getenv(childEnv) {
	case "":
		m.Run()
	case "no-name":
		app.Main(&app.Options{}, func(context.Context) error { return nil })
	case "named":
		shutdown.Register(func() { fmt.Fprintln(os.Stdout, "handler ran") })

		app.Main(&app.Options{Name: "primordium-app-test"}, func(ctx context.Context) error {
			cache, err := dirs.CacheDir()
			if err != nil {
				return err
			}

			fmt.Fprintln(os.Stdout, cache)
			fmt.Fprintln(os.Stdout, "context live:", ctx.Err() == nil)

			return shutdown.ExitError(3)
		})
	case "posture":
		app.Main(&app.Options{Name: "primordium-app-test"}, asked)
	case "posture-cleartext":
		app.Main(&app.Options{Name: "primordium-app-test", HTTP: local()}, asked)
	case "reporter-named":
		app.Main(&app.Options{
			Name:         "primordium-app-test",
			DSN:          os.Getenv(dsnEnv),
			ReporterHTTP: local(),
		}, failed)
	case "reporter-not-named":
		// What HTTP names is the default client's, and not the reporter's.
		app.Main(&app.Options{Name: "primordium-app-test", DSN: os.Getenv(dsnEnv), HTTP: local()}, failed)
	case "posture-unknown":
		app.Main(&app.Options{Name: "primordium-app-test", HTTP: xhttp.Config{TLS: noSuchLevel}}, started)
	case "reporter-unknown":
		// No DSN: the posture is one of a reporter the program has not got.
		app.Main(&app.Options{Name: "primordium-app-test", ReporterHTTP: xhttp.Config{TLS: noSuchLevel}}, started)
	default:
		os.Exit(99)
	}
}

// noSuchLevel is a TLS level xhttp has not got: a posture that cannot hold.
const noSuchLevel xhttp.TLSLevel = 99

// started says that run was reached.
func started(context.Context) error {
	fmt.Fprintln(os.Stdout, "run started")

	return nil
}

// asked makes a request in cleartext through the process's default client,
// and says what came of it.
func asked(ctx context.Context) error {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, http.NoBody)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)

	switch {
	case errors.Is(err, xhttp.ErrCleartext):
		fmt.Fprintln(os.Stdout, "cleartext refused")
	case err != nil:
		return err
	default:
		fmt.Fprintln(os.Stdout, "answered", resp.StatusCode)

		return resp.Body.Close()
	}

	return nil
}

// failed logs the one error of a program that has a crash to report.
func failed(ctx context.Context) error {
	slog.ErrorContext(ctx, "the child failed")

	return nil
}

func child(t *testing.T, mode string, env ...string) (stdout, stderr string, code int) {
	t.Helper()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// The child's directories land under a temporary home.
	home := t.TempDir()

	cmd := exec.CommandContext(t.Context(), exe)

	cmd.Env = append(os.Environ(), childEnv+"="+mode,
		"HOME="+home, "XDG_CACHE_HOME="+home, "LOCALAPPDATA="+home)
	cmd.Env = append(cmd.Env, env...)

	var out, errOut strings.Builder

	cmd.Stdout = &out
	cmd.Stderr = &errOut

	err = cmd.Run()

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return out.String(), errOut.String(), exit.ExitCode()
	}

	if err != nil {
		t.Fatal(err)
	}

	return out.String(), errOut.String(), 0
}

func TestNoNamePanics(t *testing.T) {
	t.Parallel()

	_, stderr, code := child(t, "no-name")

	if code != 2 || !strings.Contains(stderr, "Options.Name") {
		t.Fatalf("exit %d with %q", code, stderr)
	}
}

func TestNamed(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := child(t, "named")
	if code != 3 {
		t.Fatalf("exit %d, want the ExitError run asked for: %s", code, stderr)
	}

	if !strings.Contains(stdout, "primordium-app-test") {
		t.Errorf("the cache directory does not carry the name: %q", stdout)
	}

	if !strings.Contains(stdout, "context live: true") {
		t.Errorf("the context is cancelled before any signal: %q", stdout)
	}

	if !strings.HasSuffix(stdout, "handler ran\n") {
		t.Errorf("the handlers did not run after run returned: %q", stdout)
	}

	if strings.Contains(stderr, "fatal") {
		t.Errorf("Main said what the program asked for: %q", stderr)
	}

	// The logger is in place, JSON off a terminal, and the missing DSN is a
	// warning on it.
	if !strings.Contains(stderr, `"level":"WARN"`) || !strings.Contains(stderr, "dsn not provided") {
		t.Errorf("no DSN warning on the installed logger: %q", stderr)
	}
}

// TestHTTPPosture: the process's default client is under the posture
// Options.HTTP names: nothing in cleartext when it names none, and cleartext
// when it names that.
func TestHTTPPosture(t *testing.T) {
	t.Parallel()

	for mode, want := range map[string]string{
		"posture":           "cleartext refused\n",
		"posture-cleartext": "answered 204\n",
	} {
		stdout, stderr, code := child(t, mode)
		if code != 0 || stdout != want {
			t.Errorf("%s: exit %d, said %q, want %q: %s", mode, code, stdout, want, stderr)
		}
	}
}

// TestAPostureThatCannotHoldPanics: Main panics as xhttp does on such a
// posture, the default client's or the reporter's, and the reporter's with no
// DSN as well: run is not reached.
func TestAPostureThatCannotHoldPanics(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"posture-unknown", "reporter-unknown"} {
		stdout, stderr, code := child(t, mode)

		if code != 2 || !strings.Contains(stderr, "panic: xhttp:") || stdout != "" {
			t.Errorf("%s: exit %d, said %q: %s", mode, code, stdout, stderr)
		}
	}
}

// TestReporterPosture: the crash reports go under the posture
// Options.ReporterHTTP names, on a transport that is not the process's
// default. A server in cleartext is sent the report when ReporterHTTP names
// cleartext; when Options.HTTP alone does, it is sent nothing, and the program
// is told.
func TestReporterPosture(t *testing.T) {
	t.Parallel()

	for mode, delivered := range map[string]bool{"reporter-named": true, "reporter-not-named": false} {
		var (
			mu       sync.Mutex
			received []string
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)

			mu.Lock()
			defer mu.Unlock()

			received = append(received, string(body))

			w.WriteHeader(http.StatusOK)
		}))

		dsn := "http://key@" + strings.TrimPrefix(srv.URL, "http://") + "/42"

		_, stderr, code := child(t, mode, dsnEnv+"="+dsn)

		srv.Close()

		if code != 0 {
			t.Fatalf("%s: exit %d: %s", mode, code, stderr)
		}

		reported := strings.Contains(strings.Join(received, ""), "the child failed")
		told := strings.Contains(stderr, `"level":"WARN"`) &&
			strings.Contains(stderr, "the reporter could not send to its server")

		if reported != delivered || told == delivered {
			t.Errorf("%s: report delivered %t, the program told otherwise %t: %s", mode, reported, told, stderr)
		}
	}
}
