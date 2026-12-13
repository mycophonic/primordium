//go:build unix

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
	"errors"
	"fmt"
	"os"
	"syscall"
)

var errNotOwnedAlone = errors.New("not a directory of this user's own that nobody else may write")

// ownedAlone checks, without following a link, that dir is a directory of
// this user's own that nobody else may write.
func ownedAlone(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err //nolint:wrapcheck // classified by the caller
	}

	const othersMayWrite = 0o022

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&othersMayWrite != 0 {
		return fmt.Errorf("%w: %s, %v", errNotOwnedAlone, dir, info.Mode())
	}

	return nil
}
