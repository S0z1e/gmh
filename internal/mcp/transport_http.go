package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

// HTTPTransport speaks MCP Streamable HTTP (JSON-RPC over HTTP POST, accepting
// both application/json and text/event-stream responses, with Mcp-Session-Id).
type HTTPTransport struct {
	url     string
	headers map[string]string
	http    *http.Client

	mu        sync.RWMutex
	sessionID string
}

// NewHTTPTransport creates a Streamable HTTP MCP transport.
func NewHTTPTransport(endpoint string, headers map[string]string, client *http.Client) (*HTTPTransport, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("mcp http server requires a non-empty url")
	}
	if client == nil {
		client = &http.Client{}
	}
	resolved := make(map[string]string, len(headers))
	for k, v := range headers {
		resolved[k] = os.ExpandEnv(v)
	}
	return &HTTPTransport{
		url:     endpoint,
		headers: resolved,
		http:    client,
	}, nil
}

func (t *HTTPTransport) applyHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	t.mu.RLock()
	sid := t.sessionID
	t.mu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
}

func (t *HTTPTransport) recordSession(resp *http.Response) {
	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}
}

func (t *HTTPTransport) Send(ctx context.Context, req jsonRPCRequest) (jsonRPCResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return jsonRPCResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return jsonRPCResponse{}, err
	}
	t.applyHeaders(httpReq)

	resp, err := t.http.Do(httpReq)
	if err != nil {
		return jsonRPCResponse{}, fmt.Errorf("mcp http post %s: %w", req.Method, err)
	}
	defer resp.Body.Close()
	t.recordSession(resp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return jsonRPCResponse{}, fmt.Errorf("mcp http %s returned %d: %s", req.Method, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseSSEResponse(resp.Body, req.ID)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return jsonRPCResponse{}, err
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return jsonRPCResponse{}, fmt.Errorf("decode mcp http response: %w", err)
	}
	return rpcResp, nil
}

const maxMCPHTTPBytes = 16 << 20

var mcpSSEBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

func parseSSEResponse(r io.Reader, wantID int64) (jsonRPCResponse, error) {
	bp := mcpSSEBufPool.Get().(*[]byte)
	defer func() {
		if cap(*bp) <= 256<<10 {
			*bp = (*bp)[:cap(*bp)]
			mcpSSEBufPool.Put(bp)
		}
	}()
	limited := io.LimitReader(r, maxMCPHTTPBytes+1)
	sc := bufio.NewScanner(limited)
	sc.Buffer(*bp, maxMCPHTTPBytes)
	var dataLines []string
	var fallback *jsonRPCResponse
	var totalBytes int64

	flush := func() (*jsonRPCResponse, bool) {
		if len(dataLines) == 0 {
			return nil, false
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var resp jsonRPCResponse
		if err := json.Unmarshal([]byte(payload), &resp); err != nil {
			return nil, false
		}
		if id, ok := parseResponseID(resp.ID); ok && id == wantID {
			return &resp, true
		}
		if resp.Result != nil || resp.Error != nil {
			cp := resp
			fallback = &cp
		}
		return nil, false
	}

	for sc.Scan() {
		line := sc.Text()
		totalBytes += int64(len(line)) + 1
		if totalBytes > maxMCPHTTPBytes {
			return jsonRPCResponse{}, fmt.Errorf("mcp sse response exceeds %d bytes", maxMCPHTTPBytes)
		}
		if line == "" {
			if matched, ok := flush(); ok {
				return *matched, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if matched, ok := flush(); ok {
		return *matched, nil
	}
	if err := sc.Err(); err != nil {
		return jsonRPCResponse{}, err
	}
	if fallback != nil {
		return *fallback, nil
	}
	return jsonRPCResponse{}, errors.New("mcp sse stream ended without a json-rpc response")
}

func (t *HTTPTransport) Notify(ctx context.Context, method string, params any) error {
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	t.applyHeaders(httpReq)
	resp, err := t.http.Do(httpReq)
	if err != nil {
		return err
	}
	t.recordSession(resp)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.Body.Close()
}

func (t *HTTPTransport) Close() error {
	t.mu.RLock()
	sid := t.sessionID
	t.mu.RUnlock()
	if sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCallTimeout/6)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
	if err != nil {
		return nil
	}
	t.applyHeaders(req)
	resp, err := t.http.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}
	return nil
}
