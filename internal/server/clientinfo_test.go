package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/datum-cloud/datum-mcp/internal/api"
)

// The MCP client a call came from is named in the User-Agent of the requests
// that call makes. It's per session: clients sharing one server, as in http
// mode, each get their own.
func TestToolCallsNameTheirMCPClientInUserAgent(t *testing.T) {
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_API_HOSTNAME", "api.example.test")

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Header.Get("User-Agent")))
	}))
	t.Cleanup(backend.Close)

	// probe reports the User-Agent a request made with its context goes out
	// under.
	s := NewMCPServer()
	mcp.AddTool(s, &mcp.Tool{Name: "probe"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		cli, _, err := api.NewProjectHTTPClient(ctx, "demo-project")
		if err != nil {
			return nil, nil, err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, backend.URL, nil)
		resp, err := cli.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
	})

	connect := func(impl *mcp.Implementation) *mcp.ClientSession {
		ctx := context.Background()
		serverTransport, clientTransport := mcp.NewInMemoryTransports()
		if _, err := s.Connect(ctx, serverTransport, nil); err != nil {
			t.Fatalf("server connect: %v", err)
		}
		cs, err := mcp.NewClient(impl, nil).Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatalf("client connect: %v", err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}

	base := "datum-mcp/" + Version + " (" + runtime.GOOS + "/" + runtime.GOARCH
	sessions := []struct {
		cs   *mcp.ClientSession
		want string
	}{
		{connect(&mcp.Implementation{Name: "example-client", Version: "2.0"}), base + "; client=example-client/2.0)"},
		{connect(&mcp.Implementation{Name: "Other Client", Version: "1"}), base + "; client=OtherClient/1)"},
		{connect(&mcp.Implementation{Name: "()", Version: "1"}), base + ")"},
	}
	// All sessions are open before any call is made.
	for _, tc := range sessions {
		res, err := tc.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if res.IsError || len(res.Content) != 1 {
			t.Fatalf("probe failed: %+v", res.Content)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != tc.want {
			t.Errorf("User-Agent = %q, want %q", got, tc.want)
		}
	}
}
