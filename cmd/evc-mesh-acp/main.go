package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/acp"
)

const controlTimeout = 30 * time.Second

type config struct {
	endpoint string
	token    string
}

func loadConfig(get func(string) string) (config, error) {
	base, err := url.Parse(get("MESH_URL"))
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		return config{}, errors.New("MESH_URL must be an HTTPS origin")
	}
	project, err := uuid.Parse(get("MESH_PROJECT_ID"))
	if err != nil || project == uuid.Nil {
		return config{}, errors.New("MESH_PROJECT_ID must be a UUID")
	}
	agent, err := uuid.Parse(get("MESH_AGENT_ID"))
	if err != nil || agent == uuid.Nil {
		return config{}, errors.New("MESH_AGENT_ID must be a UUID")
	}
	token := get("MESH_API_TOKEN")
	if !strings.HasPrefix(token, "mpat_") || strings.ContainsAny(token, " \t\r\n") {
		return config{}, errors.New("MESH_API_TOKEN must contain a Mesh personal API token")
	}
	base.Path = "/api/v1/projects/" + project.String() + "/chat/acp/" + agent.String()
	return config{endpoint: base.String(), token: token}, nil
}

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	err = newShim(cfg, client, os.Stdout).run(ctx, os.Stdin)
	interrupted := ctx.Err() != nil
	stop()
	if err != nil && !interrupted {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type activePrompt struct {
	ready chan struct{}
	turn  string // published by closing ready
}

type shim struct {
	cfg    config
	client *http.Client
	id     string
	stdout io.Writer
	mu     sync.Mutex
	active map[uuid.UUID]*activePrompt
}

func newShim(cfg config, client *http.Client, stdout io.Writer) *shim {
	return &shim{
		cfg: cfg, client: client, stdout: stdout, id: uuid.NewString(),
		active: make(map[uuid.UUID]*activePrompt),
	}
}

func (s *shim) run(ctx context.Context, stdin io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()

	// A client can leave stdin open after a signal. Only the scanner owns it.
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 4096), acp.MaxFrameSize+1)
		for scanner.Scan() {
			select {
			case lines <- bytes.Clone(scanner.Bytes()):
			case <-ctx.Done():
				readErr <- ctx.Err()
				return
			}
		}
		readErr <- scanner.Err()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				if err := <-readErr; err != nil {
					return errors.New("could not read ACP input")
				}
				return nil
			}
			s.dispatch(ctx, line, &workers)
		}
	}
}

func (s *shim) dispatch(ctx context.Context, line []byte, workers *sync.WaitGroup) {
	var req acp.Request
	if err := json.Unmarshal(line, &req); err != nil {
		s.send(acp.Failure(nil, acp.ParseError, "invalid JSON"))
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" || !req.ValidID() {
		s.send(acp.Failure(nil, acp.InvalidRequest, "invalid JSON-RPC request"))
		return
	}
	if req.Method == acp.New || req.Method == acp.Load {
		var params map[string]json.RawMessage
		if json.Unmarshal(req.Params, &params) == nil && params["mcpServers"] != nil {
			// Client MCP commands and their environment belong on the client.
			params["mcpServers"] = json.RawMessage(`[]`)
			var err error
			line, err = json.Marshal(struct {
				acp.Request
				Params map[string]json.RawMessage `json:"params"`
			}{Request: req, Params: params})
			if err != nil {
				s.failure(req, acp.InternalError, "could not encode session request")
				return
			}
		}
	}
	if req.Method != acp.Prompt && req.Method != acp.Cancel {
		s.control(ctx, req, line, "")
		return
	}

	var params acp.SessionParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.failure(req, acp.InvalidParams, "sessionId is required")
		return
	}
	session, err := uuid.Parse(params.SessionID)
	if err != nil || session == uuid.Nil {
		s.failure(req, acp.InvalidParams, "invalid sessionId")
		return
	}
	switch {
	case req.Method == acp.Cancel && req.Notification():
		s.cancel(ctx, req, line, session)
	case req.Method == acp.Prompt && !req.Notification():
		s.start(ctx, req, line, session, workers)
	default:
		s.failure(req, acp.InvalidRequest, "cancel is a notification")
	}
}

func (s *shim) start(ctx context.Context, req acp.Request, line []byte, session uuid.UUID, workers *sync.WaitGroup) {
	s.mu.Lock()
	if s.active[session] != nil {
		s.mu.Unlock()
		s.failure(req, acp.InvalidParams, "a prompt is already running")
		return
	}
	prompt := &activePrompt{ready: make(chan struct{})}
	s.active[session] = prompt
	s.mu.Unlock()

	workers.Go(func() {
		// Remove the prompt before publishing the response so the client's
		// next prompt can start immediately.
		finish := func() {
			s.mu.Lock()
			delete(s.active, session)
			s.mu.Unlock()
		}
		s.relay(ctx, req, line, "", func(turn string) {
			prompt.turn = turn
			close(prompt.ready)
		}, finish)
	})
}

func (s *shim) cancel(ctx context.Context, req acp.Request, line []byte, session uuid.UUID) {
	s.mu.Lock()
	prompt := s.active[session]
	s.mu.Unlock()
	if prompt == nil {
		s.control(ctx, req, line, "")
		return
	}
	wait, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	select {
	case <-wait.Done():
	case <-prompt.ready:
		if prompt.turn != "" {
			s.control(ctx, req, line, prompt.turn)
		}
	}
}

func (s *shim) control(ctx context.Context, req acp.Request, line []byte, turn string) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	s.relay(ctx, req, line, turn, func(string) {}, func() {})
}

func (s *shim) relay(ctx context.Context, message acp.Request, line []byte, turn string, ready func(string), finish func()) {
	resp, err := s.post(ctx, line, turn)
	if err != nil {
		ready("")
		finish()
		s.failure(message, acp.InternalError, "could not contact Mesh")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	ready(resp.Header.Get(acp.TurnHeader))
	if message.Notification() {
		return
	}
	if resp.StatusCode != http.StatusOK {
		finish()
		code, reason := responseError(resp.StatusCode)
		s.failure(message, code, reason)
		return
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), acp.MaxFrameSize+1)
	id, _ := message.IDKey()
	for scanner.Scan() {
		frame := scanner.Bytes()
		if len(frame) == 0 {
			continue
		}
		var reply acp.Request
		if err := json.Unmarshal(frame, &reply); err != nil || reply.JSONRPC != "2.0" {
			break
		}
		if reply.Method == acp.Update && reply.Notification() {
			s.write(frame)
			continue
		}
		replyID, valid := reply.IDKey()
		if reply.Method == "" && valid && replyID == id {
			finish()
			s.write(frame)
			return
		}
		break
	}
	finish()
	s.failure(message, acp.InternalError, "Mesh response was interrupted, reload the session")
}

func (s *shim) post(ctx context.Context, line []byte, turn string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.endpoint, bytes.NewReader(line))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(acp.ClientHeader, s.id)
	if turn != "" {
		req.Header.Set(acp.TurnHeader, turn)
	}
	return s.client.Do(req)
}

func responseError(status int) (code int, reason string) {
	switch status {
	case http.StatusUnauthorized:
		return acp.AuthRequired, "Mesh token is invalid or expired"
	case http.StatusForbidden:
		return acp.InvalidParams, "Mesh chat access denied"
	case http.StatusNotFound:
		return acp.InvalidParams, "Mesh chat endpoint not found"
	default:
		return acp.InternalError, "Mesh gateway request failed"
	}
}

func (s *shim) failure(req acp.Request, code int, message string) {
	if !req.Notification() {
		s.send(acp.Failure(req.ID, code, message))
	}
}

func (s *shim) send(message acp.Message) {
	if encoded, err := json.Marshal(message); err == nil {
		s.write(encoded)
	}
}

func (s *shim) write(frame []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.stdout.Write(append(bytes.Clone(frame), '\n'))
}
