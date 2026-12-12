package rpc

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"minimalharness/internal/agent"
	"minimalharness/internal/app"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

type usageRegressionTransport func(*http.Request) (*http.Response, error)

func (f usageRegressionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func usageRegressionServer(t *testing.T, _ bool) (*Server, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("native", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	client := &llm.Client{API: "chat", Model: "fake", APIKey: "fake", BaseURL: "https://example.invalid", HTTP: &http.Client{Transport: usageRegressionTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\ndata: [DONE]\n\n"))}, nil
	})}}
	a := &app.App{Root: root, Store: store, Cfg: &agent.Config{Client: client, Session: store, Exec: &tools.Executor{Root: root}, Mode: "auto", MaxLLMAttempts: 1}}
	r := &app.Runner{App: a, Print: func(string, ...any) {}}
	out := new(bytes.Buffer)
	s := &Server{app: a, runner: r, out: out}
	a.Cfg.OnEvent = s.onEvent
	s.refreshState()
	return s, out
}
