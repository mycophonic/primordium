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

// Package store provides cache and volatile storage facilities.
// Use cases are typically temporary file creation for third-party binaries,
// and caching for network requests like blob copies.
// Specialized code may still create their own separate storage.
// This here is simply global application convenience instantiation.
//
// A store's directory belongs to one version of this module at a time. The
// processes that share a directory exclude each other by locks on files the
// stores make in it. v0.15.1 and the versions before it locked the
// directories themselves, and another file for the index: a process built on
// one of them and a process built on this one do not exclude each other, and
// must not have one directory open together. One after the other is safe
// either way: a cache or a content store that one wrote, the other reads.
package store
