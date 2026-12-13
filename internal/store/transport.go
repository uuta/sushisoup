package store

import (
	"net"
	"sync"
	"time"
)

// Bound stalled socket I/O even for queries that deliberately outlive the CLI
// context. Leave room for PostgreSQL to report its shorter statement timeout.
type boundedConn struct {
	net.Conn
	timeout               time.Duration
	mu                    sync.Mutex
	readLimit, writeLimit time.Time
}

func (c *boundedConn) deadline(limit time.Time) time.Time {
	deadline := time.Now().Add(c.timeout)
	if !limit.IsZero() && limit.Before(deadline) {
		return limit
	}
	return deadline
}

func (c *boundedConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	err := c.Conn.SetReadDeadline(c.deadline(c.readLimit))
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *boundedConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	err := c.Conn.SetWriteDeadline(c.deadline(c.writeLimit))
	c.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func (c *boundedConn) SetDeadline(limit time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readLimit, c.writeLimit = limit, limit
	return c.Conn.SetDeadline(c.deadline(limit))
}

func (c *boundedConn) SetReadDeadline(limit time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readLimit = limit
	return c.Conn.SetReadDeadline(c.deadline(limit))
}

func (c *boundedConn) SetWriteDeadline(limit time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeLimit = limit
	return c.Conn.SetWriteDeadline(c.deadline(limit))
}
