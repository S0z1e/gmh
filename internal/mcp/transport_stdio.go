package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// StdioTransport communicates with a local MCP server over newline-delimited
// JSON-RPC 2.0 on stdin/stdout.
type StdioTransport struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex

	mu        sync.Mutex
	pending   map[int64]chan jsonRPCResponse
	closed    bool
	readErr   error
	done      chan struct{}
	closeOnce sync.Once
}

// StartStdio spawns command with args and extraEnv (expanding $VAR references
// in env values) and starts reading JSON-RPC responses from stdout.
func StartStdio(command string, args []string, extraEnv map[string]string, dir string) (*StdioTransport, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("mcp stdio server requires a non-empty command")
	}
	cmd := exec.Command(command, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := os.Environ()
	for k, v := range extraEnv {
		env = append(env, k+"="+os.ExpandEnv(v))
	}
	cmd.Env = env
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp stdio stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start mcp server %q: %w", command, err)
	}

	t := &StdioTransport{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan jsonRPCResponse),
		done:    make(chan struct{}),
	}
	go t.readLoop(stdout)
	return t, nil
}

func (t *StdioTransport) readLoop(r io.Reader) {
	defer close(t.done)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var resp jsonRPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue // ignore stray non-JSON stdout noise
		}
		id, ok := parseResponseID(resp.ID)
		if !ok {
			continue // server-initiated notification or request
		}
		t.mu.Lock()
		ch, exists := t.pending[id]
		if exists {
			delete(t.pending, id)
		}
		t.mu.Unlock()
		if exists {
			ch <- resp
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	t.mu.Lock()
	t.closed = true
	t.readErr = err
	for id, ch := range t.pending {
		delete(t.pending, id)
		close(ch)
	}
	t.mu.Unlock()
}

func parseResponseID(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		if n, err := strconv.ParseInt(str, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func (t *StdioTransport) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_, err = t.stdin.Write(b)
	return err
}

func (t *StdioTransport) Send(ctx context.Context, req jsonRPCRequest) (jsonRPCResponse, error) {
	ch := make(chan jsonRPCResponse, 1)
	t.mu.Lock()
	if t.closed {
		err := t.readErr
		t.mu.Unlock()
		if err == nil {
			err = errors.New("mcp stdio transport closed")
		}
		return jsonRPCResponse{}, err
	}
	t.pending[req.ID] = ch
	t.mu.Unlock()

	if err := t.writeJSON(req); err != nil {
		t.mu.Lock()
		delete(t.pending, req.ID)
		t.mu.Unlock()
		return jsonRPCResponse{}, fmt.Errorf("write mcp request %s: %w", req.Method, err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			t.mu.Lock()
			err := t.readErr
			t.mu.Unlock()
			return jsonRPCResponse{}, fmt.Errorf("mcp server exited during %s: %v", req.Method, err)
		}
		return resp, nil
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.pending, req.ID)
		t.mu.Unlock()
		return jsonRPCResponse{}, ctx.Err()
	}
}

func (t *StdioTransport) Notify(_ context.Context, method string, params any) error {
	return t.writeJSON(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

// Alive reports whether the stdio subprocess transport is still open.
func (t *StdioTransport) Alive() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	alive := !t.closed
	t.mu.Unlock()
	return alive
}

func (t *StdioTransport) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		t.writeMu.Lock()
		_ = t.stdin.Close()
		t.writeMu.Unlock()
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		if t.cmd != nil {
			_ = t.cmd.Wait()
		}
		<-t.done
	})
	return nil
}
