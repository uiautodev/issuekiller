package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

type apiCall struct {
	method string
	path   string
	body   string
}

// callLog records fake-API requests. A test can enqueue a background job that
// keeps calling the API after checkReactions returns, so appends must be
// synchronized or the race detector flags overlapping handler goroutines.
type callLog struct {
	mu    sync.Mutex
	calls []apiCall
}

func (c *callLog) add(call apiCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *callLog) snapshot() []apiCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]apiCall(nil), c.calls...)
}

func newFakeAPI(t *testing.T, handler http.HandlerFunc) (*GH, *callLog) {
	t.Helper()
	calls := &callLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// Restore the body for the handler: tests decode request payloads, and
		// reading it here must not turn every payload into EOF.
		r.Body = io.NopCloser(bytes.NewReader(body))
		calls.add(apiCall{method: r.Method, path: r.URL.Path, body: string(body)})
		if handler != nil {
			handler(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return &GH{APIBase: srv.URL, Client: srv.Client()}, calls
}

func issueLabelsAPI(t *testing.T, labels []string) (*GH, *callLog) {
	t.Helper()
	return newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/7/labels" {
			payload := make([]map[string]string, 0, len(labels))
			for _, name := range labels {
				payload = append(payload, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

func TestSetAgentState(t *testing.T) {
	awaitingPath := "/repos/acme/app/issues/7/labels/" + url.PathEscape(awaitingLabel)
	workingPath := "/repos/acme/app/issues/7/labels/" + url.PathEscape(workingLabel)

	t.Run("already in the requested state writes nothing", func(t *testing.T) {
		gh, calls := issueLabelsAPI(t, []string{"bug", workingLabel})
		gh.SetAgentState(context.Background(), "acme/app", 7, workingLabel)
		got := calls.snapshot()
		if len(got) != 1 || got[0].method != http.MethodGet {
			t.Fatalf("calls = %+v, want a single GET", got)
		}
	})

	t.Run("switching states only touches the stale label", func(t *testing.T) {
		gh, calls := issueLabelsAPI(t, []string{awaitingLabel})
		gh.SetAgentState(context.Background(), "acme/app", 7, workingLabel)
		got := calls.snapshot()[1:]
		if len(got) != 2 {
			t.Fatalf("writes = %+v, want DELETE awaiting then POST working", got)
		}
		if got[0].method != http.MethodDelete || got[0].path != awaitingPath {
			t.Fatalf("first write = %+v, want DELETE %s", got[0], awaitingPath)
		}
		if got[1].method != http.MethodPost || got[1].path != "/repos/acme/app/issues/7/labels" {
			t.Fatalf("second write = %+v, want POST labels", got[1])
		}
		var payload struct {
			Labels []string `json:"labels"`
		}
		if err := json.Unmarshal([]byte(got[1].body), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Labels) != 1 || payload.Labels[0] != workingLabel {
			t.Fatalf("posted labels = %v, want only %s", payload.Labels, workingLabel)
		}
	})

	t.Run("clearing removes the current label", func(t *testing.T) {
		gh, calls := issueLabelsAPI(t, []string{workingLabel})
		gh.SetAgentState(context.Background(), "acme/app", 7, "")
		got := calls.snapshot()[1:]
		if len(got) != 1 || got[0].method != http.MethodDelete || got[0].path != workingPath {
			t.Fatalf("writes = %+v, want only DELETE %s", got, workingPath)
		}
	})

	t.Run("no lifecycle label adds the requested one", func(t *testing.T) {
		gh, calls := issueLabelsAPI(t, []string{"bug"})
		gh.SetAgentState(context.Background(), "acme/app", 7, awaitingLabel)
		got := calls.snapshot()[1:]
		if len(got) != 1 || got[0].method != http.MethodPost {
			t.Fatalf("writes = %+v, want only POST", got)
		}
	})

	t.Run("read failure falls back to the unconditional update", func(t *testing.T) {
		gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		gh.SetAgentState(context.Background(), "acme/app", 7, workingLabel)
		got := calls.snapshot()[1:]
		if len(got) != 3 {
			t.Fatalf("writes = %+v, want DELETE awaiting, DELETE working, POST", got)
		}
		if got[0].method != http.MethodDelete || got[0].path != awaitingPath {
			t.Fatalf("first write = %+v, want DELETE %s", got[0], awaitingPath)
		}
		if got[1].method != http.MethodDelete || got[1].path != workingPath {
			t.Fatalf("second write = %+v, want DELETE %s", got[1], workingPath)
		}
	})
}

func TestEnsureLabelsCreatesLifecycleLabels(t *testing.T) {
	gh, calls := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	gh.EnsureLabels(context.Background(), "acme/app")

	got := calls.snapshot()
	if len(got) != 6 {
		t.Fatalf("calls = %+v, want GET+POST for three labels", got)
	}
	names := map[string]string{}
	for _, call := range got {
		if call.method != http.MethodPost {
			continue
		}
		var payload struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		if err := json.Unmarshal([]byte(call.body), &payload); err != nil {
			t.Fatal(err)
		}
		names[payload.Name] = payload.Color
	}
	if names[awaitingLabel] != "fbca04" || names[workingLabel] != "1d76db" || names[securityLabel] != "b60205" {
		t.Fatalf("created labels = %+v", names)
	}
}

func TestRetryStartupOnlyRetriesTransientFailures(t *testing.T) {
	transient := &url.Error{Op: "Get", URL: "https://api.github.com/user", Err: errors.New("TLS handshake timeout")}
	calls := 0
	err := retryStartup(context.Background(), 5, 0, NewSilentLogger(), func() error {
		calls++
		if calls < 2 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryStartup = %v, want success on the second try", err)
	}
	if calls != 2 {
		t.Fatalf("attempts = %d, want 2", calls)
	}

	// A rejected credential is final: retrying it only delays the message.
	calls = 0
	rejected := &APIError{Status: http.StatusUnauthorized, Message: "Bad credentials"}
	if err := retryStartup(context.Background(), 5, 0, NewSilentLogger(), func() error {
		calls++
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatalf("retryStartup = %v, want the API error", err)
	}
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1 for a rejected token", calls)
	}
}

func TestTransientGitHubError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"network", &url.Error{Op: "Get", URL: "https://api.github.com/user", Err: errors.New("EOF")}, true},
		{"gateway", &APIError{Status: http.StatusBadGateway}, true},
		{"rate limited", &APIError{Status: http.StatusTooManyRequests}, true},
		{"unauthorized", &APIError{Status: http.StatusUnauthorized}, false},
		{"forbidden", &APIError{Status: http.StatusForbidden}, false},
		{"no token", errors.New("no GitHub token: run `issuekiller -init`"), false},
	}
	for _, test := range cases {
		if got := transientGitHubError(test.err); got != test.want {
			t.Errorf("%s: transientGitHubError = %v, want %v", test.name, got, test.want)
		}
	}
}
