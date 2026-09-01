/*
** Copyright (C) 2001-2026 Zabbix SIA
**
** This program is free software: you can redistribute it and/or modify it under the terms of
** the GNU Affero General Public License as published by the Free Software Foundation, version 3.
**
** This program is distributed in the hope that it will be useful, but WITHOUT ANY WARRANTY;
** without even the implied warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.
** See the GNU Affero General Public License for more details.
**
** You should have received a copy of the GNU Affero General Public License along with this program.
** If not, see <https://www.gnu.org/licenses/>.
**/

package conn

import (
	"context"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.zabbix.com/plugin/ember-plus/ember"
	"golang.zabbix.com/plugin/ember-plus/plugin/emberlib"
	"golang.zabbix.com/sdk/errs"
	"golang.zabbix.com/sdk/log"
	"golang.zabbix.com/sdk/uri"
)

// ErrConnectionSet error when trying to cache a connection handler that already exists.
var ErrConnectionSet = errs.New("connection handler already exists")

// ConnConfig is a configuration for a connection to the database.
type ConnConfig struct {
	URI string
}

// ConnCollection is a collection of connections to the database.
// Allows managing multiple connections.
type ConnCollection struct {
	mu        sync.Mutex
	conns     map[ConnConfig]*connHandler
	keepAlive time.Duration
	logr      log.Logger
	done      chan bool
}

type connHandler struct {
	mu               sync.Mutex
	conn             net.Conn
	conf             ConnConfig
	lastAccessTime   time.Time
	lastAccessTimeMu sync.Mutex
	logr             log.Logger
	readData         chan readResponse
	parsedData       chan parsedResponse
	pathRequest      chan expectedRequest
}

//nolint:containedctx // passed as a request via channel, so ctx is "first" parameter
type expectedRequest struct {
	ctx  context.Context
	path string
}

type parsedResponse struct {
	element ember.ElementCollection
	err     error
}

type readResponse struct {
	collection ember.ElementCollection
	err        error
}

// Init initializes a pre-allocated connection collection.
func (c *ConnCollection) Init(keepAlive int, logr log.Logger) {
	c.conns = make(map[ConnConfig]*connHandler)
	c.keepAlive = time.Duration(keepAlive) * time.Second
	c.logr = logr
	c.done = make(chan bool)

	go c.housekeeper(10 * time.Second)
}

// HandleRequest sends a request and reads response based on the provided connection parameters.
func (c *ConnCollection) HandleRequest(
	ctx context.Context,
	connectionTimeout int,
	req string,
	conf ConnConfig,
	path string,
) (ember.ElementCollection, error) {
	ch, err := c.get(connectionTimeout, conf)
	if err != nil {
		return nil, errs.Wrap(err, "failed to get conn")
	}

	ch.mu.Lock()
	defer ch.mu.Unlock()

	// turns on response expectation in the listener

	ch.pathRequest <- expectedRequest{ctx: ctx, path: path}

	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, errs.Wrap(err, "plugin context didn't have a deadline set")
	}

	err = ch.conn.SetWriteDeadline(deadline)
	if err != nil {
		return nil, errs.Wrap(err, "failed to set write deadline for connection")
	}

	err = emberlib.SendGetDirectory(ch.conn, path, req)
	if err != nil {
		cerr := c.close(conf)
		if cerr != nil {
			c.logr.Errf("connection failed %w, write connection clean-up failed, err: %w", err, cerr)
		}

		return nil, errs.Wrap(err, "failed to write to connection")
	}

	defer func() {
		err := emberlib.SendUnsubscribe(ch.conn, path, req)
		if err != nil {
			c.logr.Errf("failed to send unsubscribe, %s", err.Error())
		}
	}()

	data := <-ch.parsedData
	if data.err != nil {
		return nil, errs.Wrapf(ember.ErrElementNotFound, "failed to find element, err %s", data.err.Error())
	}

	return data.element, nil
}

// CloseAll closes all connections in the collection.
func (c *ConnCollection) CloseAll() {
	c.mu.Lock()
	defer c.mu.Unlock()

	close(c.done)

	for conf, ch := range c.conns {
		err := ch.conn.Close()
		if err != nil {
			c.logr.Errf("failed to close connection: %s", err.Error())
		}

		delete(c.conns, conf)
	}
}

// NewConnConfig creates connection configuration with provided uri string.
func NewConnConfig(rawURI string) (ConnConfig, error) {
	parsed, err := uri.New(rawURI, nil)
	if err != nil {
		return ConnConfig{}, errs.Wrap(err, "failed to parse uri")
	}

	return ConnConfig{URI: parsed.Addr()}, nil
}

func (c *ConnCollection) get(connectionTimeout int, conf ConnConfig) (*connHandler, error) {
	c.logr.Debugf("looking for connection for %s", conf.URI)

	ch := c.getConn(conf)
	if ch != nil {
		c.logr.Debugf("connection found for %s", conf.URI)

		ch.updateLastAccessTime()

		return ch, nil
	}

	c.logr.Debugf("creating new connection for %s", conf.URI)

	ch, err := newConn(connectionTimeout, conf, c.logr)
	if err != nil {
		return nil, errs.Wrap(err, "failed to create conn")
	}

	err = c.setConn(conf, ch)
	if err != nil {
		defer ch.conn.Close() //nolint:errcheck

		c.logr.Debugf("closed redundant connection %s, %s", conf.URI, err.Error())

		existing := c.getConn(conf)
		if existing == nil {
			return nil, errs.New("failed to get existing connection handler")
		}

		return existing, nil
	}

	emberLibHandler, err := emberlib.NewHandler()
	if err != nil {
		return nil, errs.Wrap(err, "failed to init ember handler")
	}

	go ch.pathReader(c, emberLibHandler)

	return ch, nil
}

// close closes the connection with the provided configuration.
func (c *ConnCollection) close(conf ConnConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	ch, ok := c.conns[conf]
	if !ok {
		return nil
	}

	err := ch.conn.Close()
	if err != nil {
		return errs.Wrap(err, "failed to close connection")
	}

	delete(c.conns, conf)

	return nil
}

// housekeeper repeatedly checks for unused connections and closes them.
func (c *ConnCollection) housekeeper(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	c.logr.Debugf("starting housekeeper")

	for {
		select {
		case <-c.done:
			c.logr.Debugf("housekeeper done")

			return
		case <-ticker.C:
			c.logr.Debugf("house keeper tick")

			c.closeUnused()
		}
	}
}

func (c *ConnCollection) closeUnused() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for conf, conn := range c.conns {
		if time.Since(conn.getLastAccessTime()) > c.keepAlive {
			err := conn.conn.Close()
			if err != nil {
				c.logr.Errf("failed to close connection: %s", conf.URI)
			}

			delete(c.conns, conf)
			c.logr.Debugf("closed unused connection: %s", conf.URI)
		}
	}
}

// getConn concurrent connections cache getter.
func (c *ConnCollection) getConn(cc ConnConfig) *connHandler {
	c.mu.Lock()
	defer c.mu.Unlock()

	ch, ok := c.conns[cc]
	if !ok {
		return nil
	}

	return ch
}

// setConn concurrent connections cache setter.
//
// Caches the connections, and returns an error if it already exists.
func (c *ConnCollection) setConn(cc ConnConfig, ch *connHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, ok := c.conns[cc]
	if ok {
		return ErrConnectionSet
	}

	c.conns[cc] = ch

	return nil
}

func (ch *connHandler) read(h *emberlib.Handler) (ember.ElementCollection, error) {
	for {
		//nolint:makezero
		// length taken from Ember+ documentation
		response := make([]byte, 1500)

		n, err := ch.conn.Read(response)
		if err != nil {
			return nil, errs.Wrap(err, "failed to read from connection")
		}

		stop := h.EmberRead(response, n)
		if stop {
			break
		}
	}

	el := h.TakeFromState()

	return el, nil
}

// updateLastAccessTime updates the last time a connection was accessed.
func (ch *connHandler) updateLastAccessTime() {
	ch.lastAccessTimeMu.Lock()
	defer ch.lastAccessTimeMu.Unlock()

	ch.lastAccessTime = time.Now()
}

// getLastAccessTime returns the last time a connection was accessed.
func (ch *connHandler) getLastAccessTime() time.Time {
	ch.lastAccessTimeMu.Lock()
	defer ch.lastAccessTimeMu.Unlock()

	return ch.lastAccessTime
}

func (ch *connHandler) pathReader(c *ConnCollection, h *emberlib.Handler) {
	go ch.reader(c, h)

	for {
		select {
		case req := <-ch.pathRequest:
			ch.logr.Tracef("got path for request %s", req.path)

			ch.parsedData <- ch.readExpected(req.ctx, req.path)
		case resp, ok := <-ch.readData:
			if !ok {
				// incase we get an error in readExpected, then we will exit this function here. As ch.reader will be
				// stopped and ch.readData chan will be closed.
				return
			}

			if resp.err != nil {
				ch.logr.Debugf("stopping pathReader for connection %s, err: %s", ch.conf.URI, resp.err.Error())

				return
			}

			ch.logr.Tracef("got not requested ember+ plus data, skipping")
		}
	}
}

func (ch *connHandler) reader(c *ConnCollection, h *emberlib.Handler) {
	for {
		emberCollection, err := ch.read(h)

		ch.readData <- readResponse{emberCollection, err}

		if err != nil {
			ch.logr.Debugf("stopping reader for connection %s, err: %s", ch.conf.URI, err.Error())

			cerr := c.close(ch.conf)
			if cerr != nil {
				ch.logr.Errf("reader connection clean-up failed, err: %w", cerr)
			}

			h.CleanUp()

			close(ch.readData)

			return
		}
	}
}

func (ch *connHandler) readExpected(ctx context.Context, path string) parsedResponse {
	for {
		select {
		case <-ctx.Done():
			ch.logr.Debugf("failed to find Ember+ response in time for request with path %s", path)

			return parsedResponse{nil, errs.New("failed to find Ember+ response in time")}
		case resp := <-ch.readData:
			if resp.err != nil {
				ch.logr.Debugf("stopping reader for connection %s, err: %s", ch.conf.URI, resp.err.Error())

				return parsedResponse{nil, errs.Wrapf(resp.err, "failed to read Ember+ response")}
			}

			gotPath, err := ch.getPath(resp.collection)
			if err != nil {
				ch.logr.Debugf("failed to read glow response: %s", err.Error())

				continue
			}

			if !ch.expectedData(path, gotPath) {
				continue
			}

			ch.logr.Tracef("found expected response with path %s", path)

			return parsedResponse{resp.collection, nil}
		}
	}
}

func (ch *connHandler) getPath(el ember.ElementCollection) ([]string, error) {
	if len(el) == 0 {
		return nil, errs.New("empty collection")
	}

	var gotPath []string

	for k := range el {
		// we care only about the path from the one element as it's a control value and every other element
		// should have the same path prefix
		gotPath = strings.Split(k.Path, ".")
		ch.logr.Tracef("path from first element %s", gotPath)

		break
	}

	return gotPath, nil
}

func (ch *connHandler) expectedData(expectedPath string, incomingPath []string) bool {
	splitExpectedPath, expectedLength := parseExpectedLength(expectedPath)
	// gotPath has to be one path element longer or the same length in case data has children and not values
	if len(incomingPath) != expectedLength && len(incomingPath) != expectedLength+1 {
		ch.logr.Tracef(
			"path %s length %d does not match the expected path %s length %d",
			incomingPath, len(incomingPath), splitExpectedPath, expectedLength,
		)

		return false
	}

	for i, v := range splitExpectedPath {
		if incomingPath[i] != v {
			ch.logr.Tracef("path %s does not match the expected %s", incomingPath, splitExpectedPath)

			return false
		}
	}

	return true
}

func parseExpectedLength(path string) ([]string, int) {
	if path == "" {
		return nil, 1
	}

	splitExpectedPath := strings.Split(path, ".")

	return splitExpectedPath, len(splitExpectedPath)
}

func newConn(connectionTimeout int, conf ConnConfig, logger log.Logger) (*connHandler, error) {
	connURI, err := uri.New(conf.URI, nil)
	if err != nil {
		return nil, errs.Wrap(err, "failed to set URI defaults")
	}

	u, err := url.Parse(connURI.String())
	if err != nil {
		return nil, errs.Wrap(err, "failed to parse URI")
	}

	d := &net.Dialer{Timeout: time.Duration(connectionTimeout) * time.Second, KeepAlive: 4 * time.Second}

	conn, err := d.Dial("tcp", u.Host)
	if err != nil {
		return nil, errs.Wrap(err, "failed to create connection")
	}

	return &connHandler{
		conn:           conn,
		lastAccessTime: time.Now(),
		logr:           logger,
		conf:           conf,
		readData:       make(chan readResponse),
		parsedData:     make(chan parsedResponse),
		pathRequest:    make(chan expectedRequest),
	}, nil
}
