package store

import (
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBoundedConnDeadlines(t *testing.T) {
	t.Run("stalled read", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		conn := &boundedConn{Conn: client, timeout: 25 * time.Millisecond}
		_, err := conn.Read(make([]byte, 1))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	})
	t.Run("context deadline", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		conn := &boundedConn{Conn: client, timeout: time.Minute}
		require.NoError(t, conn.SetDeadline(time.Now()))
		_, err := conn.Read(make([]byte, 1))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		_, err = conn.Write([]byte{1})
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	})
}
