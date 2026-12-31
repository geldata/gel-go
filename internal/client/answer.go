// This source file is part of the Gel open source project.
//
// Copyright Gel Data Inc. and the Gel authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gel

import "reflect"

// A query can be sent more than once. withRetries runs a statement again
// after a transaction conflict, and the server reports a conflicting write
// when it commits, after the data messages of that attempt were sent. So
// the rows an attempt read belong to the caller only once the call returns
// without an error. Two rules keep it that way:
//
//  1. Every attempt starts from the caller's value as it was passed in
//     (beginAnswer). The slice of Query and QuerySQL is empty, the single
//     value of QuerySingle and the JSON methods is restored.
//  2. An attempt stores its rows in the caller's slice only when its reply
//     ended without an error (execute1pX, execute2pX), and a call that
//     returns an error leaves nothing its attempts read in the caller's
//     value (dropAnswer in RunQuery).
//
// Previously the slice was emptied once per query and every attempt
// appended its rows to it, error or not. A retried statement returned the
// rows of the rolled back attempt in front of the committed ones, and a
// single value kept the row of a rolled back attempt when the next attempt
// returned none.
//
// The copy of a single value has two limits. It is shallow, so memory the
// value points to below its first level (the elements of a slice in a
// struct, a map) can still hold what a failed attempt decoded. And it reads
// the whole value, so a value that another goroutine writes while the query
// runs, which was never safe to pass, is now a data race on that read too.

// beginAnswer starts one attempt and returns the slice it collects its rows
// in.
func (q *query) beginAnswer() reflect.Value {
	q.dropAnswer()
	return q.out
}

// dropAnswer restores the caller's value to what was passed in.
func (q *query) dropAnswer() {
	switch {
	case !q.out.IsValid():
		// Execute reads no rows and has no out value.
	case q.flat():
		if q.handedIn.IsValid() {
			q.out.Set(q.handedIn)
		}
	case q.nilRows:
		// a nil slice stays nil, it does not become an empty one
		q.out.SetZero()
	default:
		q.out.SetLen(0)
	}
}

// keepHandedIn is called before an attempt decodes into the caller's single
// value. It copies the value the first time. The rows of a slice are decoded
// into values of their own and need no copy.
func (q *query) keepHandedIn() {
	if !q.handedIn.IsValid() {
		q.handedIn = reflect.New(q.out.Type()).Elem()
		q.handedIn.Set(q.out)
	}

	// A decoder writes into the backing array of a slice when that array is
	// large enough. The array is the caller's, the copy shares it, and an
	// argument of the same statement may be it. So an attempt decodes into
	// a slice of its own.
	if q.out.Kind() == reflect.Slice && q.out.Cap() > 0 {
		q.out.Set(reflect.MakeSlice(q.out.Type(), 0, 0))
	}
}
