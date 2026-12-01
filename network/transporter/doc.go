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

// Package transporter makes the HTTP client of a program that asks a server
// a lot: one under xhttp's posture, that sends again what is safe to send
// again, and that holds itself to a number of requests at once and to a rate.
//
// The posture and the retries are github.com/forkcloser/go-xhttp's and its
// retry package's, and their documentation is the contract: [Options.HTTP]
// and [Options.Retry] are their own options, unchanged. So are the errors,
// theirs and the standard library's, and a response comes back whatever its
// status, a 503 that outlasted its retries included.
//
// What this package adds is the two limits, and where each one counts:
//
//   - [Options.Parallelism] counts around the retries. A request holds its
//     place from the moment it is taken until its response's header is back,
//     or it has failed for good: through every attempt and every wait between
//     two. Reading a response's body holds no place.
//   - [Options.MaxPerSecond] counts under them. Every sending counts, a retry
//     as much as a first attempt, so a server that is failing is asked no
//     faster than one that is not. No two sendings leave closer than the
//     rate allows, whatever came before them.
//
// A request that waits for either gives up when its context is done, with the
// context's cause as its error; nothing of it was sent, and it leaves nothing
// behind for the others to wait on.
package transporter
