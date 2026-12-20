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

package dirs_test

// The contract, from dirs' docs and the platforms' own:
//   - Linux, the XDG Base Directory spec (0.8): data in $XDG_DATA_HOME, else
//     $HOME/.local/share; configuration in $XDG_CONFIG_HOME, else
//     $HOME/.config; state in $XDG_STATE_HOME, else $HOME/.local/state;
//     cache in $XDG_CACHE_HOME, else $HOME/.cache; runtime files in
//     $XDG_RUNTIME_DIR, else (go-filesystem's choice) the temporary
//     directory, which every user shares: the directory there is named for
//     the user too, <name>-<uid>, and one that is not the user's own, or that
//     others may write, is ErrFilesystemFailure.
//     A variable unset, empty or relative counts as absent: "All paths set in
//     these environment variables must be absolute. If an implementation
//     encounters a relative path in any of these variables it should
//     consider the path invalid and ignore it."
//   - macOS, Apple's File System Programming Guide: data and configuration
//     in ~/Library/Application Support, cache in ~/Library/Caches; runtime
//     files in the temporary directory. The XDG variables play no part.
//   - Windows, the Known Folders reference: data and cache under
//     %LOCALAPPDATA% (default %USERPROFILE%\AppData\Local), the cache in a
//     "cache" directory there; configuration under %APPDATA%; runtime files
//     in the temporary directory. %LOCALAPPDATA% unset, empty or relative
//     counts as absent, as an XDG variable does.
//   - No directory is a relative path: a relative home directory is no home
//     directory, and it, a relative %APPDATA% and a relative temporary
//     directory are ErrSystemFailure, with nothing created.
//   - State, where the platform names no place for it, macOS and Windows, is
//     the data directory.
//   - Every directory is the app's own, named for it; BinDir is "bin" in the
// cache, and CacheDir's sub-path names a directory within the cache; each is created if missing, readable by its owner
// alone ("If,
//     when attempting to write a file, the destination directory is
//     non-existent an attempt should be made to create it with permission
//     0700"), and an existing one keeps its mode.
//   - SetAppName takes the first name, which must be a valid path component,
//     and ignores the rest; a directory asked for before it panics.

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// expected is where each directory belongs, per the contract, given the
// environment.
func expected() map[string]string {
	home := os.Getenv("HOME")

	var data, config, state, cache string

	switch runtime.GOOS {
	case "linux":
		data = absoluteOr("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
		config = absoluteOr("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		state = absoluteOr("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
		cache = filepath.Join(absoluteOr("XDG_CACHE_HOME", filepath.Join(home, ".cache")), appName)
	case "darwin":
		data = filepath.Join(home, "Library", "Application Support")
		config = data
		state = data
		cache = filepath.Join(home, "Library", "Caches", appName)
	case "windows":
		local := absoluteOr("LOCALAPPDATA", filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Local"))

		data = local
		state = local
		config = os.Getenv("APPDATA")
		cache = filepath.Join(local, appName, "cache")
	}

	runtimeDir := filepath.Join(os.TempDir(), appName)
	if runtime.GOOS == "linux" {
		runtimeDir = sharedRuntimeDir()

		if dir := absoluteOr("XDG_RUNTIME_DIR", ""); dir != "" {
			runtimeDir = filepath.Join(dir, appName)
		}
	}

	return map[string]string{
		"DataDir":      filepath.Join(data, appName),
		"ConfigDir":    filepath.Join(config, appName),
		"StateDir":     filepath.Join(state, appName),
		"CacheDir":     cache,
		"BinDir":       filepath.Join(cache, "bin"),
		"CacheDir/x/y": filepath.Join(cache, "x", "y"),
		"RuntimeDir":   runtimeDir,
	}
}

// sharedRuntimeDir is the runtime directory where the system gives the user
// none: in the temporary directory, named for the application and the user.
func sharedRuntimeDir() string {
	return filepath.Join(os.TempDir(), appName+"-"+strconv.Itoa(os.Geteuid()))
}

// absoluteOr is the variable's value when it is an absolute path, otherwise
// the default.
func absoluteOr(variable, fallback string) string {
	if dir := os.Getenv(variable); dir != "" && filepath.IsAbs(dir) {
		return dir
	}

	return fallback
}
