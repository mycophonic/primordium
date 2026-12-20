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

// Package dirs gives a program its own directories, by the convention of the
// platform it runs on. The conventions are go.farcloser.world/filesystem/dirs',
// and each path is the one its App names; what this package adds is the
// application's name held for the whole process, set once by SetAppName, and
// directories that are created, for their owner alone, when they are asked
// for.
//
// No directory is a relative path, which names another directory wherever the
// process stands. An XDG variable or %LOCALAPPDATA% that holds one counts as
// absent. A relative home directory, %APPDATA% or temporary directory is
// ErrSystemFailure, and nothing is created.
package dirs
