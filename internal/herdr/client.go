package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"time"
)

const DefaultRPCTimeout = 5 * time.Second

type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("herdr rpc error [%s]: %s", e.Code, e.Message)
}

func IsUIBusy(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == "ui_busy"
}

func IsEventsLost(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == "events_lost"
}

type Client struct {
	SocketPath string
	Timeout    time.Duration
	seq        atomic.Uint64
}

func NewClient(socketPath string) *Client {
	if socketPath == "" {
		socketPath = os.Getenv("HERDR_SOCKET_PATH")
	}
	return &Client{
		SocketPath: socketPath,
		Timeout:    DefaultRPCTimeout,
	}
}

type rpcRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

type rpcResponse struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
}

func (c *Client) nextID() string {
	return fmt.Sprintf("quota_%d", c.seq.Add(1))
}

func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	if c.SocketPath == "" {
		return errors.New("HERDR_SOCKET_PATH is not set")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultRPCTimeout
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return fmt.Errorf("dial herdr socket: %w", err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	if params == nil {
		params = map[string]any{}
	}
	req := rpcRequest{
		ID:     c.nextID(),
		Method: method,
		Params: params,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if _, err := conn.Write(payload); err != nil {
		return fmt.Errorf("write herdr request: %w", err)
	}

	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read herdr response: %w", err)
	}
	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return fmt.Errorf("decode herdr response: %w", err)
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("decode herdr result for %s: %w", method, err)
		}
	}
	return nil
}

// Session snapshot models matching Herdr 0.9.5 wire format.
type SessionSnapshot struct {
	Version            string      `json:"version"`
	Protocol           int         `json:"protocol"`
	FocusedWorkspaceID string      `json:"focused_workspace_id"`
	FocusedTabID       string      `json:"focused_tab_id"`
	FocusedPaneID      string      `json:"focused_pane_id"`
	Workspaces         []Workspace `json:"workspaces"`
	Tabs               []TabInfo   `json:"tabs"`
	Panes              []PaneInfo  `json:"panes"`
	Agents             []AgentInfo `json:"agents"`
}

type Workspace struct {
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	Name        string `json:"name"`
	Focused     bool   `json:"focused"`
}

type TabInfo struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Focused     bool   `json:"focused"`
	PaneCount   int    `json:"pane_count"`
	AgentStatus string `json:"agent_status"`
}

type AgentSession struct {
	Source string `json:"source"`
	Agent  string `json:"agent"`
	Kind   string `json:"kind"`
	Value  string `json:"value"`
}

type PaneInfo struct {
	PaneID                string        `json:"pane_id"`
	TerminalID            string        `json:"terminal_id"`
	WorkspaceID           string        `json:"workspace_id"`
	TabID                 string        `json:"tab_id"`
	Focused               bool          `json:"focused"`
	CWD                   string        `json:"cwd"`
	ForegroundCWD         string        `json:"foreground_cwd"`
	Agent                 string        `json:"agent"`
	Label                 string        `json:"label,omitempty"`
	Name                  string        `json:"name,omitempty"`
	TerminalTitle         string        `json:"terminal_title"`
	TerminalTitleStripped string        `json:"terminal_title_stripped"`
	AgentStatus           string        `json:"agent_status"`
	AgentSession          *AgentSession `json:"agent_session,omitempty"`
}

type AgentInfo struct {
	TerminalID            string        `json:"terminal_id"`
	Agent                 string        `json:"agent"`
	TerminalTitleStripped string        `json:"terminal_title_stripped"`
	AgentStatus           string        `json:"agent_status"`
	WorkspaceID           string        `json:"workspace_id"`
	TabID                 string        `json:"tab_id"`
	PaneID                string        `json:"pane_id"`
	Focused               bool          `json:"focused"`
	CWD                   string        `json:"cwd"`
	AgentSession          *AgentSession `json:"agent_session,omitempty"`
}

func (c *Client) Ping(ctx context.Context) error {
	return c.Call(ctx, "ping", map[string]any{}, nil)
}

func (c *Client) SessionSnapshot(ctx context.Context) (*SessionSnapshot, error) {
	var res struct {
		Type     string          `json:"type"`
		Snapshot SessionSnapshot `json:"snapshot"`
	}
	if err := c.Call(ctx, "session.snapshot", map[string]any{}, &res); err != nil {
		return nil, err
	}
	return &res.Snapshot, nil
}

func (c *Client) PaneGet(ctx context.Context, paneID string) (*PaneInfo, error) {
	var res struct {
		Type string   `json:"type"`
		Pane PaneInfo `json:"pane"`
	}
	if err := c.Call(ctx, "pane.get", map[string]any{"pane_id": paneID}, &res); err != nil {
		return nil, err
	}
	return &res.Pane, nil
}

type NotificationParams struct {
	Title    string `json:"title"`
	Body     string `json:"body,omitempty"`
	Position string `json:"position,omitempty"`
	Sound    string `json:"sound,omitempty"`
}

func (c *Client) NotificationShow(ctx context.Context, params NotificationParams) error {
	return c.Call(ctx, "notification.show", params, nil)
}

type PluginPaneOpenParams struct {
	PluginID     string            `json:"plugin_id"`
	Entrypoint   string            `json:"entrypoint"`
	Placement    string            `json:"placement,omitempty"`
	WorkspaceID  string            `json:"workspace_id,omitempty"`
	TargetPaneID string            `json:"target_pane_id,omitempty"`
	Direction    string            `json:"direction,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Focus        *bool             `json:"focus,omitempty"`
}

type PluginPaneOpenResult struct {
	Type   string `json:"type"`
	PaneID string `json:"pane_id,omitempty"`
	Pane   *struct {
		PaneID string `json:"pane_id"`
	} `json:"pane,omitempty"`
}

func (c *Client) PluginPaneOpen(ctx context.Context, params PluginPaneOpenParams) (string, error) {
	var res PluginPaneOpenResult
	if err := c.Call(ctx, "plugin.pane.open", params, &res); err != nil {
		return "", err
	}
	if res.PaneID != "" {
		return res.PaneID, nil
	}
	if res.Pane != nil {
		return res.Pane.PaneID, nil
	}
	return "", nil
}

func (c *Client) PluginPaneClose(ctx context.Context, paneID string) error {
	return c.Call(ctx, "plugin.pane.close", map[string]any{"pane_id": paneID}, nil)
}

func (c *Client) AgentFocus(ctx context.Context, target string) error {
	return c.Call(ctx, "agent.focus", map[string]any{"target": target}, nil)
}

func (c *Client) PopupClose(ctx context.Context) error {
	return c.Call(ctx, "popup.close", map[string]any{}, nil)
}

type Subscription struct {
	Type   string `json:"type"`
	PaneID string `json:"pane_id,omitempty"`
}

type Event struct {
	Type        string `json:"type"`
	PaneID      string `json:"pane_id,omitempty"`
	TabID       string `json:"tab_id,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Agent       string `json:"agent,omitempty"`
	AgentStatus string `json:"agent_status,omitempty"`
	PrevStatus  string `json:"previous_agent_status,omitempty"`
	Raw         json.RawMessage
}

// EventStream maintains a live events.subscribe connection.
type EventStream struct {
	conn   net.Conn
	reader *bufio.Reader
}

func (c *Client) Subscribe(ctx context.Context, subs []Subscription) (*EventStream, error) {
	if c.SocketPath == "" {
		return nil, errors.New("HERDR_SOCKET_PATH is not set")
	}
	dialer := net.Dialer{Timeout: DefaultRPCTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("dial herdr events socket: %w", err)
	}
	req := rpcRequest{
		ID:     c.nextID(),
		Method: "events.subscribe",
		Params: map[string]any{"subscriptions": subs},
	}
	payload, err := json.Marshal(req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	payload = append(payload, '\n')
	_ = conn.SetWriteDeadline(time.Now().Add(DefaultRPCTimeout))
	if _, err := conn.Write(payload); err != nil {
		conn.Close()
		return nil, fmt.Errorf("write subscribe request: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	reader := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(DefaultRPCTimeout))
	line, err := reader.ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("read subscribe ack: %w", err)
	}
	_ = conn.SetReadDeadline(time.Time{})

	var resp rpcResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		conn.Close()
		return nil, fmt.Errorf("decode subscribe ack: %w", err)
	}
	if resp.Error != nil {
		conn.Close()
		return nil, resp.Error
	}
	return &EventStream{conn: conn, reader: reader}, nil
}

func (s *EventStream) Next(ctx context.Context) (*Event, error) {
	if s == nil || s.conn == nil {
		return nil, errors.New("event stream closed")
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = s.conn.SetReadDeadline(time.Now())
		case <-done:
		}
	}()
	line, err := s.reader.ReadBytes('\n')
	close(done)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	var envelope struct {
		ID    string          `json:"id"`
		Error *RPCError       `json:"error,omitempty"`
		Event json.RawMessage `json:"event,omitempty"`
		Type  string          `json:"type,omitempty"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return nil, fmt.Errorf("decode event line: %w", err)
	}
	if envelope.Error != nil {
		return nil, envelope.Error
	}

	rawEv := envelope.Event
	if len(rawEv) == 0 {
		rawEv = line
	}
	var ev Event
	if err := json.Unmarshal(rawEv, &ev); err != nil {
		return nil, fmt.Errorf("decode event payload: %w", err)
	}
	ev.Raw = rawEv
	return &ev, nil
}

func (s *EventStream) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}
