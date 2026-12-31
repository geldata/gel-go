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

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/geldata/gel-go/gelcfg"
	"github.com/geldata/gel-go/gelerr"
	"github.com/geldata/gel-go/internal"
	"github.com/geldata/gel-go/internal/buff"
	"github.com/geldata/gel-go/internal/cache"
	"github.com/geldata/gel-go/internal/codecs"
	"github.com/geldata/gel-go/internal/descriptor"
	"github.com/geldata/gel-go/internal/soc"
)

// These tests need no server. The client talks over an in-memory pipe to a
// goroutine that plays the server's replies, so a conflict arrives exactly
// where a real server sends it: after the rows of the attempt.

// playedVersions: 3.0 is what a Gel 6 or 7 server speaks (execute2pX), 1.0
// is the older flow with the same reading loop (execute1pX).
var playedVersions = []struct {
	name    string
	version internal.ProtocolVersion
}{
	{"protocol 3.0", protocolVersion3p0},
	{"protocol 1.0", internal.ProtocolVersion{Major: 1, Minor: 0}},
}

const playedCmd = "insert Seat { holder := <str>$0 } unless conflict"

// playedFrame encodes one protocol message: the type byte, a uint32 length
// that counts itself, and the payload.
func playedFrame(msg Message, payload []byte) []byte {
	b := make([]byte, 0, 5+len(payload))
	b = append(b, byte(msg))
	b = binary.BigEndian.AppendUint32(b, uint32(len(payload)+4))
	return append(b, payload...)
}

// readyMsg is a ReadyForCommand: no annotations, transaction state idle.
var readyMsg = playedFrame(ReadyForCommand, []byte{0, 0, 'I'})

// rowMsg is a Data message with one str.
func rowMsg(s string) []byte {
	b := []byte{0, 1}
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return playedFrame(Data, append(b, s...))
}

// conflictMsg is the ErrorResponse a conflicting write gets when it
// commits: TransactionSerializationError, which makes the client retry.
func conflictMsg() []byte {
	msg := "could not serialize access due to concurrent update"
	b := []byte{0x78} // severity: error
	b = binary.BigEndian.AppendUint32(b, 0x05_03_01_01)
	b = binary.BigEndian.AppendUint32(b, uint32(len(msg)))
	b = append(b, msg...)
	return playedFrame(ErrorResponse, append(b, 0, 0)) // no attributes
}

// completeMsg is a CommandComplete: no annotations, the capabilities of a
// write, a status and no state.
func completeMsg() []byte {
	b := []byte{0, 0}
	b = binary.BigEndian.AppendUint64(b, capabilitiesModifications)
	b = binary.BigEndian.AppendUint32(b, 6)
	b = append(b, "INSERT"...)
	b = append(b, make([]byte, 16+4)...) // zero state id, empty state
	return playedFrame(CommandComplete, b)
}

// newPlayedConn is a pooled connection over an in-memory pipe whose other
// end, returned, stands in for the server.
func newPlayedConn(
	t *testing.T,
	version internal.ProtocolVersion,
) (*transactableConn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	pc := &protocolConnection{
		soc:                 &autoClosingSocket{conn: client},
		acquireReaderSignal: make(chan struct{}, 1),
		readerChan:          make(chan *buff.Reader, 1),
		protocolVersion:     version,
		stateCodec:          codecs.NoOpEncoder,
		cacheCollection: cacheCollection{
			typeIDCache:       cache.New(10),
			inCodecCache:      cache.New(10),
			outCodecCache:     cache.New(10),
			capabilitiesCache: cache.New(10),
		},
	}
	toBeDeserialized := make(chan *soc.Data, 2)
	go soc.Read(pc.soc, soc.NewMemPool(4, 256*1024), toBeDeserialized)
	if err := pc.releaseReader(buff.NewReader(toBeDeserialized)); err != nil {
		t.Fatal(err)
	}

	return &transactableConn{reconnectingConn: &reconnectingConn{
		borrowableConn:  borrowableConn{conn: pc},
		cacheCollection: pc.cacheCollection,
	}}, server
}

// play replies to the n-th statement the client sends with replies[n] and
// reports how many statements it was sent. A statement past the script gets
// no reply, so the client's ctx ends the test.
func play(server net.Conn, replies ...[][]byte) (asked func() int) {
	var n atomic.Int32
	go func() {
		// one Read takes a whole statement: the client writes it at once
		// and the pipe does not buffer
		buf := make([]byte, 64*1024)
		for {
			if _, err := server.Read(buf); err != nil {
				return
			}
			i := int(n.Add(1)) - 1
			if i >= len(replies) {
				continue
			}
			for _, m := range replies[i] {
				if _, err := server.Write(m); err != nil {
					return
				}
			}
		}
	}()

	return func() int { return int(n.Load()) }
}

// runPlayed runs playedCmd through RunQuery on a connection that knows the
// statement the way a first run leaves it: no arguments to encode, a str
// (bytes for a []byte out) for every row, and a write, so only a conflict
// is retried.
func runPlayed(
	t *testing.T,
	c *transactableConn,
	method string,
	out interface{},
	attempts int,
) error {
	t.Helper()
	rule := gelcfg.NewRetryRule().
		WithAttempts(attempts).
		WithBackoff(func(int) time.Duration { return time.Millisecond })
	cfg := &QueryConfig{
		RetryOptions: gelcfg.NewRetryOptions().WithDefault(rule),
	}

	// the probe gets an out of its own: NewQuery empties a slice
	probeOut := reflect.New(reflect.TypeOf(out).Elem()).Interface()
	probe, err := NewQuery(
		method, playedCmd, nil, c.Capabilities1pX(), nil, probeOut, true,
		cfg, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	var decoder codecs.Decoder = &codecs.StrCodec{ID: codecs.StrID}
	if _, ok := out.(*[]byte); ok {
		decoder = &codecs.BytesCodec{ID: codecs.BytesID}
	}
	key := makeKey(probe)
	c.typeIDCache.Put(
		key, idPair{in: descriptor.IDZero, out: decoder.DescriptorID()},
	)
	c.inCodecCache.Put(descriptor.IDZero, codecs.NoOpEncoder)
	c.outCodecCache.Put(
		codecKey{ID: decoder.DescriptorID(), Type: probe.outType},
		decoder,
	)
	c.capabilitiesCache.Put(key, capabilitiesModifications)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return RunQuery(ctx, c, method, playedCmd, out, nil, nil, cfg, false)
}

// TestRetriedStatementReturnsOnlyItsLastAttempt: the server sends a row,
// then the conflict that makes the client retry, and on the second attempt
// the row it committed. The caller reads one row, the committed one. It
// used to read two, the rolled back row first.
func TestRetriedStatementReturnsOnlyItsLastAttempt(t *testing.T) {
	for _, p := range playedVersions {
		t.Run(p.name, func(t *testing.T) {
			c, server := newPlayedConn(t, p.version)
			asked := play(server,
				[][]byte{rowMsg("rolled back"), conflictMsg(), readyMsg},
				[][]byte{rowMsg("committed"), completeMsg(), readyMsg},
			)

			var rows []string
			if err := runPlayed(t, c, "Query", &rows, 3); err != nil {
				t.Fatal(err)
			}
			if asked() != 2 {
				t.Fatalf("the statement was sent %d times, want 2", asked())
			}
			if len(rows) != 1 || rows[0] != "committed" {
				t.Fatalf("read %q, want only the committed row", rows)
			}
		})
	}
}

// TestRetriedSingleValueIsRestoredBeforeTheNextAttempt: a QuerySingle whose
// first attempt read a row that was rolled back and whose second attempt
// returns no row. The value used to keep the rolled back row behind the
// NoDataError.
func TestRetriedSingleValueIsRestoredBeforeTheNextAttempt(t *testing.T) {
	for _, p := range playedVersions {
		t.Run(p.name, func(t *testing.T) {
			c, server := newPlayedConn(t, p.version)
			asked := play(server,
				[][]byte{rowMsg("rolled back"), conflictMsg(), readyMsg},
				[][]byte{completeMsg(), readyMsg},
			)

			value := "passed in"
			err := runPlayed(t, c, "QuerySingle", &value, 3)

			var gelErr gelerr.Error
			if !errors.As(err, &gelErr) ||
				!gelErr.Category(gelerr.NoDataError) {
				t.Fatalf("got %v, want a NoDataError", err)
			}
			if asked() != 2 {
				t.Fatalf("the statement was sent %d times, want 2", asked())
			}
			if value != "passed in" {
				t.Fatalf("the value reads %q, want it as passed in", value)
			}
		})
	}
}

// TestRetriedSingleValueReadsItsLastAttempt: the second attempt returns a
// row.
func TestRetriedSingleValueReadsItsLastAttempt(t *testing.T) {
	c, server := newPlayedConn(t, protocolVersion3p0)
	play(server,
		[][]byte{rowMsg("rolled back"), conflictMsg(), readyMsg},
		[][]byte{rowMsg("committed"), completeMsg(), readyMsg},
	)

	value := "passed in"
	if err := runPlayed(t, c, "QuerySingle", &value, 3); err != nil {
		t.Fatal(err)
	}
	if value != "committed" {
		t.Fatalf("the value reads %q, want the committed row", value)
	}
}

// TestCallThatReturnsAnErrorLeavesNoRows: every attempt meets the conflict.
// The caller gets the conflict and no row, because each one was rolled
// back. It used to get the error with both rolled back rows in the slice,
// and the rolled back row in a single value.
func TestCallThatReturnsAnErrorLeavesNoRows(t *testing.T) {
	rolledBackTwice := func() [][][]byte {
		return [][][]byte{
			{rowMsg("rolled back 1"), conflictMsg(), readyMsg},
			{rowMsg("rolled back 2"), conflictMsg(), readyMsg},
		}
	}
	wantConflict := func(t *testing.T, err error) {
		t.Helper()
		var gelErr gelerr.Error
		if !errors.As(err, &gelErr) ||
			!gelErr.Category(gelerr.TransactionSerializationError) {
			t.Fatalf("got %v, want the conflict", err)
		}
	}

	for _, p := range playedVersions {
		t.Run(p.name+" rows", func(t *testing.T) {
			c, server := newPlayedConn(t, p.version)
			asked := play(server, rolledBackTwice()...)

			var rows []string
			wantConflict(t, runPlayed(t, c, "Query", &rows, 2))
			if asked() != 2 {
				t.Fatalf("the statement was sent %d times, want 2", asked())
			}
			if rows != nil {
				t.Fatalf("read %#v behind an error, want nil as passed in",
					rows)
			}
		})

		t.Run(p.name+" single value", func(t *testing.T) {
			c, server := newPlayedConn(t, p.version)
			play(server, rolledBackTwice()...)

			value := "passed in"
			wantConflict(t, runPlayed(t, c, "QuerySingle", &value, 2))
			if value != "passed in" {
				t.Fatalf("the value reads %q, want it as passed in", value)
			}
		})
	}
}

// TestQueryKeepsNilAndEmptySlicesApart: a statement that returns no row
// leaves a nil slice nil and an empty one empty (a caller that renders the
// slice as JSON tells null from []), and rows already in the slice are gone
// as before.
func TestQueryKeepsNilAndEmptySlicesApart(t *testing.T) {
	for name, passed := range map[string][]string{
		"nil":    nil,
		"empty":  {},
		"filled": {"left over"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newPlayedConn(t, protocolVersion3p0)
			play(server, [][]byte{completeMsg(), readyMsg})

			rows := passed
			if err := runPlayed(t, c, "Query", &rows, 3); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 || (rows == nil) != (passed == nil) {
				t.Fatalf("passed in %#v, got back %#v", passed, rows)
			}
		})
	}
}

// TestFailedAttemptNeverWritesTheCallersBytes: a single value that is a
// filled slice. A decoder writes into a backing array that is large enough,
// so a rolled back attempt used to leave its bytes in the caller's array,
// where the restored value read them and an argument of the next attempt
// could be them.
func TestFailedAttemptNeverWritesTheCallersBytes(t *testing.T) {
	c, server := newPlayedConn(t, protocolVersion3p0)
	play(server,
		[][]byte{rowMsg("undone"), conflictMsg(), readyMsg},
		[][]byte{completeMsg(), readyMsg},
	)

	array := []byte("passed in, with room")
	value := array[:9]
	err := runPlayed(t, c, "QuerySingle", &value, 3)

	var gelErr gelerr.Error
	if !errors.As(err, &gelErr) || !gelErr.Category(gelerr.NoDataError) {
		t.Fatalf("got %v, want a NoDataError", err)
	}
	if string(value) != "passed in" ||
		string(array) != "passed in, with room" {
		t.Fatalf("the value reads %q in the array %q", value, array)
	}
}

// TestCommittedBytesAreTheLastAttemptsOwn: the same value when the second
// attempt returns a row.
func TestCommittedBytesAreTheLastAttemptsOwn(t *testing.T) {
	c, server := newPlayedConn(t, protocolVersion3p0)
	play(server,
		[][]byte{rowMsg("undone"), conflictMsg(), readyMsg},
		[][]byte{rowMsg("committed"), completeMsg(), readyMsg},
	)

	array := []byte("passed in, with room")
	value := array[:9]
	if err := runPlayed(t, c, "QuerySingle", &value, 3); err != nil {
		t.Fatal(err)
	}
	if string(value) != "committed" ||
		string(array) != "passed in, with room" {
		t.Fatalf("the value reads %q in the array %q", value, array)
	}
}

// TestDroppedRowsOfANilSliceAreNil: rows a good reply stored are dropped
// when the statement is sent again (a read whose connection broke after the
// reply). A slice passed in nil is nil again, an empty one empty.
func TestDroppedRowsOfANilSliceAreNil(t *testing.T) {
	for name, passed := range map[string][]string{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			rows := passed
			q, err := NewQuery(
				"Query", playedCmd, nil, 0, nil, &rows, true, &QueryConfig{},
				false,
			)
			if err != nil {
				t.Fatal(err)
			}

			rows = append(rows, "stored by an attempt")
			q.dropAnswer()
			if len(rows) != 0 || (rows == nil) != (passed == nil) {
				t.Fatalf("passed in %#v, got back %#v", passed, rows)
			}
		})
	}
}

// BenchmarkKeepHandedIn measures the copy a single value costs once per
// query that returns a row.
func BenchmarkKeepHandedIn(b *testing.B) {
	type row struct {
		ID     [16]byte
		Name   string
		Title  string
		Counts [8]int64
		Tags   []string
	}
	var out row
	q, err := NewQuery(
		"QuerySingle", playedCmd, nil, 0, nil, &out, true, &QueryConfig{},
		false,
	)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		q.handedIn = reflect.Value{}
		q.keepHandedIn()
	}
}
