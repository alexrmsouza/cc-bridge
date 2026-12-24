package transport

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var namePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

const (
	maxFrameBytes        = 1 << 20
	maxRetainedTextBytes = 64 << 10
	frameTimeout         = 30 * time.Second
)

type Target struct {
	PID        int
	SessionID  string
	SocketPath string
	ProcStart  string
	PIDDomain  string
}

type Incoming struct {
	Type      string
	MessageID string
	From      string
	Text      string
	Status    string
	Truncated bool
	SessionID string
}

type Client struct {
	configDir   string
	address     string
	token       string
	listener    net.Listener
	cleanup     func() error
	incoming    chan Incoming
	done        chan struct{}
	closeOnce   sync.Once
	mu          sync.Mutex
	connections map[net.Conn]struct{}
	wg          sync.WaitGroup
	closeErr    error
}

type frame struct {
	Type       string   `json:"type"`
	Token      string   `json:"token,omitempty"`
	Version    int      `json:"msgV,omitempty"`
	MessageID  string   `json:"msg_id,omitempty"`
	OriginalID string   `json:"orig_msg_id,omitempty"`
	SessionID  string   `json:"session_id,omitempty"`
	From       string   `json:"from,omitempty"`
	Priority   string   `json:"priority,omitempty"`
	Subtype    string   `json:"subtype,omitempty"`
	Status     string   `json:"status,omitempty"`
	Message    *message `json:"message,omitempty"`
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// New opens the callback inbox. name is 32 hexadecimal characters that stay the
// same across restarts, so that replies to earlier messages still arrive.
func New(configDir, name string) (*Client, error) {
	if configDir == "" {
		return nil, errors.New("Claude configuration directory is required")
	}
	if !namePattern.MatchString(name) {
		return nil, errors.New("callback name must be 32 lowercase hexadecimal characters")
	}

	token, err := randomHex()
	if err != nil {
		return nil, err
	}
	listener, address, cleanup, err := listen(configDir, name, token)
	if err != nil {
		return nil, err
	}
	client := &Client{
		configDir:   configDir,
		address:     address,
		token:       token,
		listener:    listener,
		cleanup:     cleanup,
		incoming:    make(chan Incoming, 32),
		done:        make(chan struct{}),
		connections: make(map[net.Conn]struct{}),
	}

	client.wg.Add(1)
	go client.accept()
	return client, nil
}

// Incoming returns messages received from native peers, including reply messages
// and delivery notices where supported by Claude Code.
func (c *Client) Incoming() <-chan Incoming { return c.incoming }

// Close shuts down the listener and removes only this client's own registration.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.listener.Close()
		c.mu.Lock()
		for conn := range c.connections {
			conn.Close()
		}
		c.mu.Unlock()
		c.wg.Wait()
		close(c.incoming)
		c.closeErr = c.cleanup()
	})
	return c.closeErr
}

func (c *Client) Send(ctx context.Context, target Target, messageID, text, priority string) error {
	ctx, cancel := context.WithTimeout(ctx, frameTimeout)
	defer cancel()
	if messageID == "" || target.SessionID == "" || text == "" {
		return errors.New("message ID, target session ID and message text are required")
	}
	if priority != "next" && priority != "now" && priority != "later" {
		return errors.New("invalid message priority")
	}
	select {
	case <-c.done:
		return net.ErrClosed
	default:
	}

	authToken, err := validateTarget(c.configDir, target)
	if err != nil {
		return err
	}
	address := "uds:" + c.address
	content := fmt.Sprintf("<cross-session-message from=\"%s\" from-name=\"cc-bridge\">\n%s\n</cross-session-message>", address, text)
	payload := frame{
		Type:      "user",
		Version:   1,
		MessageID: messageID,
		SessionID: target.SessionID,
		From:      address,
		Priority:  priority,
		Message:   &message{Role: "user", Content: content},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if len(encoded)+1 > maxFrameBytes {
		return errors.New("message exceeds the native frame size limit")
	}

	conn, err := dial(ctx, target.SocketPath)
	if err != nil {
		return fmt.Errorf("connect to Claude inbox: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(frameTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	writer := bufio.NewWriter(conn)
	if authToken != "" {
		if err := json.NewEncoder(writer).Encode(frame{Type: "auth", Token: authToken}); err != nil {
			return err
		}
	}
	if _, err := writer.Write(encoded); err != nil {
		return err
	}
	if err := writer.WriteByte('\n'); err != nil {
		return err
	}
	return writer.Flush()
}

func (c *Client) accept() {
	defer c.wg.Done()
	for {
		conn, err := c.listener.Accept()
		if err != nil {
			return
		}
		c.mu.Lock()
		select {
		case <-c.done:
			conn.Close()
			c.mu.Unlock()
			return
		default:
			if len(c.connections) >= 16 {
				conn.Close()
				c.mu.Unlock()
				continue
			}
			c.connections[conn] = struct{}{}
			c.wg.Add(1)
		}
		c.mu.Unlock()
		go c.read(conn)
	}
}

func (c *Client) read(conn net.Conn) {
	defer c.wg.Done()
	defer func() {
		conn.Close()
		c.mu.Lock()
		delete(c.connections, conn)
		c.mu.Unlock()
	}()

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxFrameBytes)
	authenticated := !requiresAuth()
	first := true
	for {
		conn.SetReadDeadline(time.Now().Add(frameTimeout))
		if !scanner.Scan() {
			return
		}
		var received frame
		if err := json.Unmarshal(scanner.Bytes(), &received); err != nil {
			return
		}
		if first {
			first = false
			if received.Type == "auth" {
				if subtle.ConstantTimeCompare([]byte(received.Token), []byte(c.token)) != 1 {
					return
				}
				authenticated = true
				continue
			}
		}
		if !authenticated {
			return
		}
		item, ok := asIncoming(received)
		if !ok {
			continue
		}
		select {
		case c.incoming <- item:
		case <-c.done:
			return
		}
	}
}

func asIncoming(received frame) (Incoming, bool) {
	if len(received.MessageID) > 128 || len(received.OriginalID) > 128 || len(received.From) > 512 || len(received.SessionID) > 128 || len(received.Status) > 64 || len(received.Subtype) > 64 {
		return Incoming{}, false
	}
	if received.Version != 0 && received.Version != 1 {
		return Incoming{}, false
	}
	item := Incoming{
		Type:      received.Type,
		MessageID: received.MessageID,
		From:      received.From,
		SessionID: received.SessionID,
		Status:    received.Status,
	}
	switch received.Type {
	case "user":
		if received.Message == nil || received.Message.Role != "user" {
			return Incoming{}, false
		}
		item.Text = unwrap(received.Message.Content)
		if len(item.Text) > maxRetainedTextBytes {
			end := maxRetainedTextBytes
			for end > 0 && !utf8.RuneStart(item.Text[end]) {
				end--
			}
			item.Text = strings.Clone(item.Text[:end])
			item.Truncated = true
		}
	case "control":
		item.Type = received.Subtype
		if received.OriginalID != "" {
			item.MessageID = received.OriginalID
		}
		if item.Type == "" {
			return Incoming{}, false
		}
	default:
		return Incoming{}, false
	}
	return item, true
}

func unwrap(value string) string {
	const prefix = "<cross-session-message "
	const suffix = "\n</cross-session-message>"
	if strings.HasPrefix(value, prefix) && strings.HasSuffix(value, suffix) {
		if i := strings.Index(value, ">\n"); i >= 0 {
			return value[i+2 : len(value)-len(suffix)]
		}
	}
	return value
}

func randomHex() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes[:]), nil
}
