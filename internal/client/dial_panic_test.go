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
	"bytes"
	"context"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A dial that panics never returns: a panic in the code that reads the
// handshake, or anything else below Pool.Acquire. A process that recovers
// panics, as net/http does for every request, lives on, so what the dial
// held has to come back: the pool's mutex when it was the pool's first
// dial, the slot the dial was for, and the socket it had opened.

// poolWithoutConfig is a pool whose every dial panics, on its nil Cfg.
// Nothing is connected and the pool is not sized yet.
func poolWithoutConfig() *Pool {
	closed := false
	return &Pool{
		isClosed:             &closed,
		isClosedMutex:        &sync.RWMutex{},
		potentialConnsMutext: &sync.Mutex{},
		freeConns:            make(chan func() *transactableConn, 1),
		Concurrency:          2,
	}
}

// requireDialPanic acquires a connection and requires the panic of the
// dial to reach the caller.
func requireDialPanic(t *testing.T, p *Pool) {
	t.Helper()
	panicked := func() (v interface{}) {
		defer func() { v = recover() }()
		_, _ = p.Acquire(context.Background())
		return nil
	}()
	_, isRuntimeError := panicked.(runtime.Error)
	require.True(t, isRuntimeError,
		"Acquire ended with %v, want the dial's panic", panicked)
}

func TestPanicInThePoolsFirstDialReleasesTheMutex(t *testing.T) {
	p := poolWithoutConfig()

	requireDialPanic(t, p)

	require.True(t, p.potentialConnsMutext.TryLock(),
		"the pool's mutex is still locked: every later Acquire "+
			"blocks forever, whatever its context")
	p.potentialConnsMutext.Unlock()
}

func TestPanicInADialFreesItsSlot(t *testing.T) {
	p := poolWithoutConfig()
	// the pool is sized and both of its slots are free
	p.potentialConns = make(chan struct{}, 2)
	p.potentialConns <- struct{}{}
	p.potentialConns <- struct{}{}

	requireDialPanic(t, p)

	assert.Equal(t, 2, len(p.potentialConns),
		"free slots: the dial that panicked kept its slot")
}

// closeAfterThreeReads is a socket whose Close waits until its third Read
// has returned. soc.Read hands each read on through a channel of two, so
// by then two reads wait there with nobody to take them, and the next one
// parks it. The wait is bounded: closedEarly says that the third read
// never came.
type closeAfterThreeReads struct {
	net.Conn
	reads       atomic.Int32
	third       chan struct{}
	closedEarly atomic.Bool
}

func (c *closeAfterThreeReads) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.reads.Add(1) == 3 {
		close(c.third)
	}
	return n, err
}

func (c *closeAfterThreeReads) Close() error {
	select {
	case <-c.third:
	case <-time.After(5 * time.Second):
		c.closedEarly.Store(true)
	}
	return c.Conn.Close()
}

// socketReadLoops counts the goroutines of the process that are in
// soc.Read.
func socketReadLoops() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Count(buf[:n], []byte("/internal/soc.Read("))
		}
		buf = make([]byte, 2*len(buf))
	}
}

// The server's first message is a ServerHandshake cut to one byte, and the
// client panics as it reads the protocol version out of it. Behind that
// message the server sends more than soc.Read's channel holds, and the
// socket closes only once that much was read: closing alone then leaves
// soc.Read parked, so the test fails in every run unless the rest is
// dropped too.
func TestPanicInTheHandshakeClosesTheSocket(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	hungUp := make(chan struct{})
	go func() {
		defer close(hungUp)
		answer := append(
			[]byte{byte(ServerHandshake), 0, 0, 0, 5, 3},
			make([]byte, 3*256*1024)...,
		)
		buf := make([]byte, 64*1024)
		if _, err := server.Read(buf); err != nil {
			return
		}
		if _, err := server.Write(answer); err != nil {
			return
		}
		for {
			if _, err := server.Read(buf); err != nil {
				return
			}
		}
	}()

	before := socketReadLoops()
	conn := &closeAfterThreeReads{Conn: client, third: make(chan struct{})}
	socket := &autoClosingSocket{conn: conn}
	panicked := func() (v interface{}) {
		defer func() { v = recover() }()
		_, err := handshake(
			context.Background(), socket, &connConfig{}, cacheCollection{})
		return err
	}()
	_, isRuntimeError := panicked.(runtime.Error)
	require.True(t, isRuntimeError, "handshake ended with %v, "+
		"want the panic of the code that reads the message", panicked)
	require.False(t, conn.closedEarly.Load(), "soc.Read took the "+
		"server's answer in fewer than three reads: nothing parks it")

	select {
	case <-hungUp:
	case <-time.After(time.Second):
		require.FailNow(t,
			"the socket of the dial that panicked is still open")
	}
	assert.Eventually(t,
		func() bool { return socketReadLoops() <= before },
		2*time.Second, 10*time.Millisecond,
		"a goroutine is still in soc.Read for the socket of the dial "+
			"that panicked")
}
