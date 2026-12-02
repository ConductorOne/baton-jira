package connector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

const gatewayPathPrefix = "/api.atlassian.com/ex/jira/11111111-2222-3333-4444-555555555555/"

func TestGenerateIssueURL(t *testing.T) {
	const gatewayURL = "https://api.atlassian.com/ex/jira/11111111-2222-3333-4444-555555555555"

	tests := []struct {
		name         string
		gatewayMode  bool
		originalURL  string
		serverStatus int
		serverBody   string
		wantCalls    int32
		want         func(serverURL string) string
	}{
		{
			name:        "classic token uses client base URL without calling serverInfo",
			gatewayMode: false,
			wantCalls:   0,
			want:        func(string) string { return "https://example.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "gateway client uses site URL from serverInfo",
			gatewayMode:  true,
			serverStatus: http.StatusOK,
			serverBody:   `{"baseUrl":"https://example.atlassian.net"}`,
			wantCalls:    1,
			want:         func(string) string { return "https://example.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "serverInfo site URL with trailing slash is trimmed",
			gatewayMode:  true,
			serverStatus: http.StatusOK,
			serverBody:   `{"baseUrl":"https://example.atlassian.net/"}`,
			wantCalls:    1,
			want:         func(string) string { return "https://example.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "serverInfo failure falls back to original site URL",
			gatewayMode:  true,
			originalURL:  "https://original.atlassian.net/",
			serverStatus: http.StatusUnauthorized,
			serverBody:   `{}`,
			wantCalls:    2,
			want:         func(string) string { return "https://original.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "empty serverInfo base URL falls back to original site URL",
			gatewayMode:  true,
			originalURL:  "https://original.atlassian.net",
			serverStatus: http.StatusOK,
			serverBody:   `{"baseUrl":""}`,
			wantCalls:    2,
			want:         func(string) string { return "https://original.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "gateway serverInfo base URL is ignored",
			gatewayMode:  true,
			originalURL:  "https://original.atlassian.net",
			serverStatus: http.StatusOK,
			serverBody:   `{"baseUrl":"` + gatewayURL + `"}`,
			wantCalls:    2,
			want:         func(string) string { return "https://original.atlassian.net/browse/PROJ-1" },
		},
		{
			name:         "no usable site URL falls back to client base URL",
			gatewayMode:  true,
			originalURL:  gatewayURL,
			serverStatus: http.StatusInternalServerError,
			serverBody:   `{}`,
			wantCalls:    2,
			want:         func(serverURL string) string { return serverURL + "/browse/PROJ-1" },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				if r.URL.Path != gatewayPathPrefix+"rest/api/3/serverInfo" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.serverStatus)
				_, _ = w.Write([]byte(tt.serverBody))
			}))
			defer server.Close()

			clientURL := "https://example.atlassian.net"
			if tt.gatewayMode {
				clientURL = server.URL + gatewayPathPrefix
			}

			j := newTestJira(t, clientURL)
			j.originalURL = tt.originalURL

			ctx := t.Context()
			for i := 0; i < 2; i++ {
				got, err := j.generateIssueURL(ctx, "PROJ-1")
				if err != nil {
					t.Fatalf("generateIssueURL returned error: %v", err)
				}
				if want := tt.want(server.URL); got != want {
					t.Errorf("generateIssueURL() = %q, want %q", got, want)
				}
			}

			if got := atomic.LoadInt32(&calls); got != tt.wantCalls {
				t.Errorf("serverInfo calls = %d, want %d", got, tt.wantCalls)
			}
		})
	}
}

func newGatewayServer(t *testing.T, calls *int32, handler func(w http.ResponseWriter)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.URL.Path != gatewayPathPrefix+"rest/api/3/serverInfo" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestGenerateIssueURLCancelledContextIsNotCached(t *testing.T) {
	var calls int32
	server := newGatewayServer(t, &calls, func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"baseUrl":"https://example.atlassian.net"}`))
	})

	j := newTestJira(t, server.URL+gatewayPathPrefix)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := j.generateIssueURL(cancelled, "PROJ-1")
	if err != nil {
		t.Fatalf("generateIssueURL returned error: %v", err)
	}
	if want := server.URL + "/browse/PROJ-1"; got != want {
		t.Errorf("with cancelled context: generateIssueURL() = %q, want %q", got, want)
	}

	got, err = j.generateIssueURL(t.Context(), "PROJ-1")
	if err != nil {
		t.Fatalf("generateIssueURL returned error: %v", err)
	}
	if want := "https://example.atlassian.net/browse/PROJ-1"; got != want {
		t.Errorf("after cancelled context: generateIssueURL() = %q, want %q", got, want)
	}
}

func TestGenerateIssueURLStopsRetryingAfterRepeatedFailures(t *testing.T) {
	var calls int32
	server := newGatewayServer(t, &calls, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{}`))
	})

	j := newTestJira(t, server.URL+gatewayPathPrefix)

	for i := 0; i < maxSiteURLAttempts+3; i++ {
		if _, err := j.generateIssueURL(t.Context(), "PROJ-1"); err != nil {
			t.Fatalf("generateIssueURL returned error: %v", err)
		}
	}

	if got := atomic.LoadInt32(&calls); got != maxSiteURLAttempts {
		t.Errorf("serverInfo calls = %d, want %d", got, maxSiteURLAttempts)
	}
}
