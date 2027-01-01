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
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// poolOfOne returns a pool whose single slot is held by an idle connection
// over an in-memory pipe, and the server's end of that pipe.
func poolOfOne(t *testing.T) (*Pool, net.Conn) {
	t.Helper()

	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	conn := &transactableConn{reconnectingConn: &reconnectingConn{}}
	conn.conn = &protocolConnection{soc: &autoClosingSocket{conn: client}}

	isClosed := false
	p := &Pool{
		isClosedMutex:        &sync.RWMutex{},
		isClosed:             &isClosed,
		Concurrency:          1,
		potentialConns:       make(chan struct{}, 1),
		potentialConnsMutext: &sync.Mutex{},
		freeConns:            make(chan func() *transactableConn, 1),
	}
	p.freeConns <- func() *transactableConn { return conn }

	return p, server
}

// assertAbandoned checks that the pool's one slot is free for a new
// connection and that the connection which held it was closed.
func assertAbandoned(t *testing.T, p *Pool, server net.Conn) {
	t.Helper()

	assert.Equal(t, 1, len(p.potentialConns), "the slot is free")
	assert.Equal(t, 0, len(p.freeConns), "the connection is not reused")

	// A deadline cannot be set on a pipe whose other end is closed, so the
	// read gets a goroutine of its own.
	read := make(chan error, 1)
	go func() {
		_, err := server.Read(make([]byte, 1))
		read <- err
	}()

	select {
	case err := <-read:
		assert.Equal(t, io.EOF, err, "the connection is closed")
	case <-time.After(time.Second):
		assert.Fail(t, "the connection is still open")
	}
}

func TestPoolWithReleasesTheConnection(t *testing.T) {
	p, _ := poolOfOne(t)
	ctx := context.Background()

	err := p.With(ctx, func(*PoolConn) error { return nil })
	require.NoError(t, err)
	assert.Equal(t, 1, len(p.freeConns), "the connection is idle again")

	failed := errors.New("the call failed")
	err = p.With(ctx, func(*PoolConn) error { return failed })
	assert.Equal(t, failed, err)
	assert.Equal(t, 1, len(p.freeConns), "the connection is idle again")
}

func TestPoolWithFreesTheSlotWhenTheCallPanics(t *testing.T) {
	p, server := poolOfOne(t)

	assert.PanicsWithValue(t, "the call panics", func() {
		_ = p.With(context.Background(), func(*PoolConn) error {
			panic("the call panics")
		})
	})

	assertAbandoned(t, p, server)
}

func TestPoolWithFreesTheSlotWhenTheCallExitsItsGoroutine(t *testing.T) {
	p, server := poolOfOne(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.With(context.Background(), func(*PoolConn) error {
			runtime.Goexit()
			return nil
		})
	}()
	<-done

	assertAbandoned(t, p, server)
}
