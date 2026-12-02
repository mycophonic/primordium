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
// again, and that holds itself to a number of requests at once and to a pace.
//
// Every part is github.com/forkcloser/go-xhttp's: the posture is xhttp's, the
// retries its retry package's, the two limits its limit package's, and their
// documentation is the contract. [Options.HTTP] and [Options.Retry] are
// their own options, unchanged; [Options.Parallelism] is limit.Parallel's
// count and [Options.Interval] limit.Spaced's interval. So are the errors,
// theirs and the standard library's, and a response comes back whatever its
// status, a 503 that outlasted its retries included.
//
// What this package adds is the order they are put in, which is where each
// limit counts:
//
//   - [Options.Parallelism] counts around the retries. A request holds its
//     place through every attempt and every wait between two, and then until
//     its response's body is read to its end or closed. A body left open
//     keeps its place for as long as its request's context lasts.
//   - [Options.Interval] counts under them. Every sending is spaced, a retry
//     as much as a first attempt, so a server that is failing is asked no
//     faster than one that is not.
package transporter
