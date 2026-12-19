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

package dirs

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	fdirs "go.farcloser.world/filesystem/dirs"

	"github.com/mycophonic/primordium/fault"
	"github.com/mycophonic/primordium/filesystem/internal"
)

//nolint:gochecknoglobals // resolved once per process
var (
	nameOnce sync.Once
	name     string
	app      fdirs.App
)

// SetAppName sets the application's name, which names every directory. It is
// called once, before any directory is asked for: later calls are ignored. A
// name go-filesystem's dirs.For refuses panics.
func SetAppName(appName string) {
	nameOnce.Do(func() {
		named, err := fdirs.For(appName)
		if err != nil {
			panic(err)
		}

		name, app = appName, named
	})
}

// application is the App of the name SetAppName set. Without one, asking for
// a directory panics.
func application() fdirs.App {
	if name == "" {
		panic("dirs: a directory was asked for before SetAppName")
	}

	return app
}

// HomeDir returns the current user's home directory, HomeDir of
// go-filesystem's dirs: $HOME on Unix, %USERPROFILE% on Windows. Without one
// it is ErrSystemFailure, over that package's ErrNoHome: a process without a
// home, as a service account's or a bare container's, is the machine's doing,
// not the program's.
func HomeDir() (string, error) {
	home, err := fdirs.HomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: %w", fault.ErrSystemFailure, err)
	}

	return home, nil
}

// created is dir, made if it does not exist, for its owner alone. A
// directory that could not be named, err, is ErrSystemFailure; one that could
// not be made is ErrFilesystemFailure.
func created(dir string, err error) (string, error) {
	if err != nil {
		return "", fmt.Errorf("%w: %w", fault.ErrSystemFailure, err)
	}

	if err = os.MkdirAll(dir, internal.DirPermissionsPrivate); err != nil {
		return "", fmt.Errorf("%w: %w", fault.ErrFilesystemFailure, err)
	}

	return dir, nil
}

// DataDir returns the application's directory for its own data, App.Data of
// go-filesystem's dirs, created if it does not exist.
func DataDir() (string, error) {
	return created(application().Data())
}

// StateDir returns the application's directory for state, App.State of
// go-filesystem's dirs, created if it does not exist. On macOS and Windows it
// is DataDir.
func StateDir() (string, error) {
	return created(application().State())
}

// ConfigDir returns the application's directory for the user's configuration,
// App.Config of go-filesystem's dirs, created if it does not exist. Nowhere
// to put it is ErrSystemFailure.
func ConfigDir() (string, error) {
	return created(application().Config())
}

// CacheDir returns the application's directory for what it can make or fetch
// again, App.Cache of go-filesystem's dirs, or the directory sub names within
// it, created if it does not exist.
func CacheDir(sub ...string) (string, error) {
	cache, err := application().Cache()

	return created(filepath.Join(append([]string{cache}, sub...)...), err)
}

// BinDir returns the application's directory for the tools it installs: "bin"
// in CacheDir, as they can be fetched again.
func BinDir() (string, error) {
	return CacheDir("bin")
}

// RuntimeDir returns the application's directory for what lives as long as
// the session does, a socket or a lock: App.Runtime of go-filesystem's dirs,
// created if it does not exist.
//
// Where the system gives the user no such place, it is <name>-<uid> in a
// temporary directory every user shares, where another user can make it
// first: one that is not a directory of this user's own, or that others may
// write, is ErrFilesystemFailure.
func RuntimeDir() (string, error) {
	dir, err := created(application().Runtime())
	if err != nil {
		return "", err
	}

	// The shared one is the only one not named for the application alone.
	if filepath.Base(dir) != name {
		if err = ownedAlone(dir); err != nil {
			return "", fmt.Errorf("%w: runtime directory: %w", fault.ErrFilesystemFailure, err)
		}
	}

	return dir, nil
}
