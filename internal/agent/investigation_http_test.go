package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"minimalharness/internal/llm"
)

func TestDelegateUsesConfiguredProviderTransport(t *testing.T) {
	c := subtaskConfig(t, nil)
	var calls atomic.Int32
	c.Client = fakeBudgetClient(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			resp := budgetResponse(delegateSSE())
			resp.Header.Add("Set-Cookie", "policy=active; Path=/")
			return resp, nil
		case 2:
			cookie, err := r.Cookie("policy")
			if err != nil || cookie.Value != "active" || r.URL.String() != "https://example.invalid/v1/chat/completions" || r.Header.Get("X-Policy") != "required" || r.GetBody == nil {
				return nil, fmt.Errorf("child transport lost the original endpoint, headers, cookies or replayable body")
			}
			copy, err := r.GetBody()
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(copy)
			copy.Close()
			if err != nil || !strings.Contains(string(body), "find the fixture") {
				return nil, fmt.Errorf("wrong child provider request")
			}
			// Leave the HTTP body open after [DONE]. The worker must consume
			// complete SSE events before the transport reaches EOF.
			reader, writer := io.Pipe()
			go func() {
				_, _ = io.WriteString(writer, textSSE("finding from configured transport"))
				<-r.Context().Done()
				_ = writer.Close()
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}, nil
		case 3:
			return budgetResponse(textSSE("parent done")), nil
		}
		return nil, fmt.Errorf("unexpected provider call")
	})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.Client.HTTP.Jar = jar
	c.Client.Headers = map[string]string{"X-Policy": "required"}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	answer, usage, err := c.Run(ctx, []llm.Message{{Role: "user", Content: "work"}})
	if err != nil || answer != "parent done" || calls.Load() != 3 {
		t.Fatalf("requests=%d answer=%q err=%v", calls.Load(), answer, err)
	}
	if report := savedSubtask(t, c); report.Status != "completed" || report.Result != "finding from configured transport" {
		t.Fatalf("wrong child receipt: %+v", report)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 3 || totals.Usage.TotalTokens != 61 || usage.TotalTokens != 61 {
		t.Fatalf("usage=%+v session=%+v err=%v", usage, totals, err)
	}
}

func TestCancelChildWhileConfiguredTransportIsStuck(t *testing.T) {
	c := subtaskConfig(t, nil)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	c.Client = fakeBudgetClient(func(r *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return budgetResponse(delegateSSE()), nil
		case 2:
			close(started)
			<-release // simulate a transport callback that ignores cancellation
			return nil, context.Canceled
		default:
			return budgetResponse(textSSE("parent continued")), nil
		}
	})
	id := make(chan string, 1)
	c.OnEvent = func(e Event) {
		if e.Kind == EventSubtaskStarted {
			id <- e.InvocationID
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		text, _, err := c.Run(ctx, []llm.Message{{Role: "user", Content: "work"}})
		if err == nil && text != "parent continued" {
			err = fmt.Errorf("parent answer = %q", text)
		}
		result <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("child did not reach the configured transport")
	}
	if !c.CancelSubtask(<-id) {
		t.Fatal("live child rejected cancellation")
	}
	select {
	case err := <-result:
		if err != nil || savedSubtask(t, c).Status != "cancelled" {
			t.Fatalf("wrong result after cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent waited for an unresponsive provider transport")
	}
}
