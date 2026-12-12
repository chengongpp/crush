// Package dsh is a small client for the DeepSeek Harness web host API.
//
// It speaks the two wire surfaces the Web GUI itself uses:
//
//   - unary Remote RPC: POST /api/<namespace>/<method> with a Connection
//     client-request envelope, answered with a server-response envelope;
//   - Remote streams: the multiplexed /api/remote.mux WebSocket, where one
//     socket carries independently cancellable logical streams opened with an
//     `open` frame and delivered as `item`/`error`/`end` frames.
//
// Authentication is the launch-token exchange: GET /connect?token=…
// sets a signed API cookie that every later HTTP and WebSocket request uses.
package dsh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Config identifies the host to drive.
type Config struct {
	// BaseURL is the host root, e.g. http://chmetal:3080.
	BaseURL string
	// Token is the launch token from `dsh web`'s entry URL.
	Token string
	// Interactions is "answer" to participate in forwarded human
	// interactions (approvals and questions), "none" to observe only.
	Interactions string
}

// RPCError is a structured failure returned by the host.
type RPCError struct {
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

// Client is one authenticated connection to a running harness host.
type Client struct {
	baseURL string
	token   string
	http    *http.Client

	mux *mux
}

// New creates a client for the given host. Call Connect before use.
func New(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("dsh: base URL is required")
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("dsh: invalid base URL: %w", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	c := &Client{
		baseURL: base,
		token:   strings.TrimSpace(cfg.Token),
		http: &http.Client{
			Jar:     jar,
			Timeout: 0,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	interactions := cfg.Interactions
	if interactions == "" {
		interactions = "answer"
	}
	c.mux = newMux(c, interactions)
	return c, nil
}

// BaseURL returns the host root this client drives.
func (c *Client) BaseURL() string { return c.baseURL }

// Connect exchanges the launch token for the API cookie.
func (c *Client) Connect(ctx context.Context) error {
	if c.token == "" {
		return errors.New("dsh: a launch token is required (pass --dsh-token or DSH_WEB_TOKEN)")
	}
	u := c.baseURL + "/connect?" + url.Values{
		"token":        {c.token},
		"interactions": {c.mux.interactions},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("dsh: connect: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusSeeOther && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dsh: token exchange failed: HTTP %d", resp.StatusCode)
	}
	if len(c.cookies()) == 0 {
		return errors.New("dsh: token exchange returned no API cookie")
	}
	return nil
}

func (c *Client) cookies() []*http.Cookie {
	u, _ := url.Parse(c.baseURL)
	return c.http.Jar.Cookies(u)
}

func (c *Client) cookieHeader() string {
	var b strings.Builder
	for _, ck := range c.cookies() {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		b.WriteString(ck.Name)
		b.WriteString("=")
		b.WriteString(ck.Value)
	}
	return b.String()
}

// Call invokes one unary Remote method. args is the named argument object
// (`{...}`) placed under the envelope's `args` field; pass nil for no
// arguments.
func (c *Client) Call(ctx context.Context, method string, args any) (json.RawMessage, error) {
	if args == nil {
		args = map[string]any{}
	}
	payload := map[string]any{"args": args}
	rpcID := uuid.NewString()
	body, err := json.Marshal(map[string]any{
		"type":    "client-request",
		"rpcId":   rpcID,
		"method":  method,
		"payload": payload,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dsh: %s: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("dsh: %s: HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var envelope struct {
		Type   string `json:"type"`
		RPCID  string `json:"rpcId"`
		Result struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
			Error *RPCError       `json:"error"`
		} `json:"result"`
	}
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("dsh: %s: decode response: %w", method, err)
	}
	if envelope.Type != "server-response" {
		return nil, fmt.Errorf("dsh: %s: unexpected envelope type %q", method, envelope.Type)
	}
	if envelope.RPCID != rpcID {
		return nil, fmt.Errorf("dsh: %s: response id mismatch", method)
	}
	if !envelope.Result.OK {
		if envelope.Result.Error == nil {
			return nil, fmt.Errorf("dsh: %s: failed without an error", method)
		}
		return nil, envelope.Result.Error
	}
	value := envelope.Result.Value
	if len(value) == 0 || string(value) == "null" {
		value = json.RawMessage("null")
	}
	return value, nil
}

// DecodeValue calls method and decodes its result into out.
func (c *Client) DecodeValue(ctx context.Context, method string, args, out any) error {
	raw, err := c.Call(ctx, method, args)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("dsh: %s: decode value: %w", method, err)
	}
	return nil
}

// StreamFrame is one downlink frame of a logical stream.
type StreamFrame struct {
	// Value is the item payload for item frames.
	Value json.RawMessage
	// Err is set for error frames.
	Err error
	// End reports a terminal end frame.
	End bool
}

// Stream is one open logical stream in the mux socket.
type Stream struct {
	ID string

	c      *Client
	frames chan StreamFrame
	once   sync.Once
	closed atomic.Bool
}

// OpenStream opens one logical stream and returns its downlink channel.
// The channel closes after an end or error frame or when the stream is
// cancelled (via Close or a socket failure).
func (c *Client) OpenStream(ctx context.Context, endpoint string, args any) (*Stream, error) {
	if args == nil {
		args = map[string]any{}
	}
	return c.mux.open(ctx, endpoint, map[string]any{"args": args})
}

// Close cancels this logical stream.
func (s *Stream) Close() {
	s.once.Do(func() {
		s.closed.Store(true)
		if s.c != nil && s.c.mux != nil {
			s.c.mux.cancel(s.ID)
		}
	})
}

func (s *Stream) deliver(f StreamFrame) bool {
	if s.closed.Load() {
		return false
	}
	select {
	case s.frames <- f:
		return true
	default:
		// A slow consumer must not wedge the reader; drop the frame.
		return false
	}
}

// ---------------------------------------------------------------------------
// mux socket
// ---------------------------------------------------------------------------

type mux struct {
	c            *Client
	interactions string

	mu       sync.Mutex
	conn     *websocket.Conn
	writeMu  sync.Mutex
	streams  map[string]*Stream
	gen      int
	closed   bool
	onClose  func(error)
	connectW chan struct{}
}

func newMux(c *Client, interactions string) *mux {
	return &mux{
		c:            c,
		interactions: interactions,
		streams:      make(map[string]*Stream),
	}
}

// OnClose registers a callback fired when the physical socket goes away.
func (c *Client) OnClose(fn func(error)) {
	c.mux.mu.Lock()
	c.mux.onClose = fn
	c.mux.mu.Unlock()
}

func (m *mux) wsURL() string {
	base := m.c.baseURL
	switch {
	case strings.HasPrefix(base, "https://"):
		base = "wss://" + strings.TrimPrefix(base, "https://")
	case strings.HasPrefix(base, "http://"):
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}
	return base + "/api/remote.mux"
}

func (m *mux) ensureConn() (*websocket.Conn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != nil {
		return m.conn, nil
	}
	if m.closed {
		return nil, errors.New("dsh: client is closed")
	}
	header := http.Header{}
	header.Set("Cookie", m.c.cookieHeader())
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		Proxy:            http.ProxyFromEnvironment,
	}
	conn, resp, err := dialer.Dial(m.wsURL(), header)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("dsh: mux connect: HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("dsh: mux connect: %w", err)
	}
	m.conn = conn
	m.gen++
	gen := m.gen
	go m.readLoop(conn, gen)
	return conn, nil
}

func (m *mux) open(ctx context.Context, endpoint string, payload any) (*Stream, error) {
	conn, err := m.ensureConn()
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	s := &Stream{ID: id, c: m.c, frames: make(chan StreamFrame, 128)}
	m.mu.Lock()
	m.streams[id] = s
	m.mu.Unlock()
	open := map[string]any{
		"type":     "open",
		"streamId": id,
		"endpoint": endpoint,
		"payload":  payload,
	}
	if err := m.write(conn, open); err != nil {
		m.finish(id, StreamFrame{Err: err, End: true})
		return nil, err
	}
	// The caller's context cancels the logical stream only while it is
	// alive; a stream survives its setup context.
	if ctx != nil {
		if done := ctx.Done(); done != nil {
			go func() {
				<-done
				s.Close()
			}()
		}
	}
	return s, nil
}

func (m *mux) write(conn *websocket.Conn, v any) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(v)
}

func (m *mux) cancel(id string) {
	conn := m.conn
	if conn == nil {
		m.finish(id, StreamFrame{Err: errors.New("dsh: stream cancelled"), End: true})
		return
	}
	_ = m.write(conn, map[string]any{"type": "cancel", "streamId": id})
	m.finish(id, StreamFrame{Err: context.Canceled, End: true})
}

func (m *mux) finish(id string, f StreamFrame) {
	m.mu.Lock()
	s := m.streams[id]
	delete(m.streams, id)
	m.mu.Unlock()
	if s != nil {
		s.deliver(f)
		close(s.frames)
	}
}

func (m *mux) readLoop(conn *websocket.Conn, gen int) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			m.onSocketLoss(gen, err)
			return
		}
		var frame struct {
			Type     string          `json:"type"`
			StreamID string          `json:"streamId"`
			Value    json.RawMessage `json:"value"`
			Error    *RPCError       `json:"error"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "item":
			m.mu.Lock()
			s := m.streams[frame.StreamID]
			m.mu.Unlock()
			if s != nil {
				s.deliver(StreamFrame{Value: frame.Value})
			}
		case "error":
			e := frame.Error
			if e == nil {
				e = &RPCError{Code: "gateway/internal", Message: "stream failed"}
			}
			m.finish(frame.StreamID, StreamFrame{Err: e, End: true})
		case "end":
			m.finish(frame.StreamID, StreamFrame{End: true})
		}
	}
}

func (m *mux) onSocketLoss(gen int, err error) {
	m.mu.Lock()
	if m.gen != gen || m.closed {
		m.mu.Unlock()
		return
	}
	conn := m.conn
	m.conn = nil
	streams := make(map[string]*Stream, len(m.streams))
	for id, s := range m.streams {
		streams[id] = s
		delete(m.streams, id)
	}
	onClose := m.onClose
	m.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	for _, s := range streams {
		s.deliver(StreamFrame{Err: err, End: true})
		close(s.frames)
	}
	if onClose != nil {
		onClose(err)
	}
}

// Close tears the client down.
func (c *Client) Close() {
	c.mux.mu.Lock()
	c.mux.closed = true
	conn := c.mux.conn
	c.mux.conn = nil
	streams := make(map[string]*Stream, len(c.mux.streams))
	for id, s := range c.mux.streams {
		streams[id] = s
		delete(c.mux.streams, id)
	}
	c.mux.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	for _, s := range streams {
		s.deliver(StreamFrame{Err: errors.New("dsh: client closed"), End: true})
		close(s.frames)
	}
}

// Frames returns the stream's downlink channel.
func (s *Stream) Frames() <-chan StreamFrame { return s.frames }
