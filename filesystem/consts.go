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

package filesystem

import (
	"github.com/mycophonic/primordium/filesystem/internal"
)

const (
	// FilePermissionsDefault is the mode of a file every user may read, before
	// the umask. What belongs to one user takes FilePermissionsPrivate.
	FilePermissionsDefault = internal.FilePermissionsDefault
	// DirPermissionsDefault is the mode of a directory every user may list and
	// enter, before the umask. What belongs to one user takes
	// DirPermissionsPrivate.
	DirPermissionsDefault = internal.DirPermissionsDefault
	// FilePermissionsPrivate is the permission for private files, only readable and writable by the owner.
	FilePermissionsPrivate = internal.FilePermissionsPrivate
	// DirPermissionsPrivate is the permission for private directories, only readable, writable, and executable by the
	// owner.
	DirPermissionsPrivate = internal.DirPermissionsPrivate
)
