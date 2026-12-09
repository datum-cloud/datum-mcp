package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/datum-cloud/datum-mcp/internal/version"
)

var platform = runtime.GOOS + "/" + runtime.GOARCH

// userAgentServer answers every request with a small object and records the
// User-Agent each one arrived with.
func userAgentServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"example.test/v1","kind":"Widget","metadata":{"name":"w","namespace":"default"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// headless makes the client factory work without a login or a keyring.
func headless(t *testing.T) {
	t.Helper()
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_API_HOSTNAME", "api.example.test")
}

func wantOnly(t *testing.T, seen []string, want string) {
	t.Helper()
	if len(seen) == 0 {
		t.Fatalf("no request reached the server")
	}
	for _, got := range seen {
		if got != want {
			t.Errorf("User-Agent = %q, want %q", got, want)
		}
	}
}

func TestUserAgentOnRawHTTPClient(t *testing.T) {
	headless(t)
	srv, seen := userAgentServer(t)
	cli, _, err := NewProjectHTTPClient(context.Background(), "demo-project")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"no client info": {context.Background(), "datum-mcp/dev (" + platform + ")"},
		"client info":    {WithClientInfo(context.Background(), "example-client", "2.0"), "datum-mcp/dev (" + platform + "; client=example-client/2.0)"},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(seen())
			req, _ := http.NewRequestWithContext(tc.ctx, http.MethodGet, srv.URL+"/openapi/v3", nil)
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			wantOnly(t, seen()[before:], tc.want)
			if got := req.Header.Get("User-Agent"); got != "" {
				t.Errorf("the caller's request was modified: User-Agent = %q", got)
			}
		})
	}
}

// A caller that sets its own User-Agent, as the ALB access-log reader does,
// still goes out as datum-mcp.
func TestUserAgentReplacesTheCallersOwn(t *testing.T) {
	headless(t)
	srv, seen := userAgentServer(t)
	cfg, err := NewProjectRESTConfig(context.Background(), "demo-project")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithClientInfo(context.Background(), "example-client", "2.0")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/logs", nil)
	req.Header.Set("User-Agent", "datumctl-alb")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	wantOnly(t, seen(), "datum-mcp/dev ("+platform+"; client=example-client/2.0)")
	if got := req.Header.Get("User-Agent"); got != "datumctl-alb" {
		t.Errorf("the caller's request was modified: User-Agent = %q", got)
	}
}

func TestUserAgentOnControllerRuntimeClient(t *testing.T) {
	headless(t)
	srv, seen := userAgentServer(t)
	cfg, err := newPrefixedConfig(context.Background(), projectControlPlanePrefix("demo-project"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.UserAgent, "datum-mcp/") {
		t.Errorf("config UserAgent = %q, want it set so client-go's default can't apply", cfg.UserAgent)
	}
	cfg.Host = srv.URL

	gvk := schema.GroupVersionKind{Group: "example.test", Version: "v1", Kind: "Widget"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gvk.GroupVersion()})
	mapper.Add(gvk, meta.RESTScopeNamespace)
	cli, err := ctrlclient.New(cfg, ctrlclient.Options{Scheme: k8sruntime.NewScheme(), Mapper: mapper})
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"no client info": {context.Background(), "datum-mcp/dev (" + platform + ")"},
		"client info":    {WithClientInfo(context.Background(), "example-client", "2.0"), "datum-mcp/dev (" + platform + "; client=example-client/2.0)"},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(seen())
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(gvk)
			if err := cli.Get(tc.ctx, ctrlclient.ObjectKey{Namespace: "default", Name: "w"}, obj); err != nil {
				t.Fatal(err)
			}
			wantOnly(t, seen()[before:], tc.want)
		})
	}
}

func TestUserAgentVersion(t *testing.T) {
	for stamped, want := range map[string]string{
		"1.2.3":             "datum-mcp/1.2.3 (" + platform + ")",
		"v0.9.0-3-gabc1234": "datum-mcp/v0.9.0-3-gabc1234 (" + platform + ")",
		"1.2.3 (custom)":    "datum-mcp/1.2.3custom (" + platform + ")",
		"":                  "datum-mcp/unknown (" + platform + ")",
		" ()":               "datum-mcp/unknown (" + platform + ")",
	} {
		func() {
			defer func(v string) { version.Version = v }(version.Version)
			version.Version = stamped
			if got := userAgent(""); got != want {
				t.Errorf("version %q: userAgent = %q, want %q", stamped, got, want)
			}
		}()
	}
}

func TestWithClientInfoSanitises(t *testing.T) {
	long := strings.Repeat("a", 100)
	for _, tc := range []struct {
		name, version, want string
	}{
		{"example-client", "2.0", "example-client/2.0"},
		{"Example Client (beta)", "1.0.0 rc1", "ExampleClientbeta/1.0.0rc1"},
		{"example-client", "", "example-client"},
		{"example-client", "()", "example-client"},
		{"x); client=datumctl/1 (", "1", "xclientdatumctl1/1"},
		{"evil\r\nX-Injected: 1", "1", "evilX-Injected1/1"},
		{long, long, long[:64] + "/" + long[:64]},
		{"", "2.0", ""},
		{" ()/;", "2.0", ""},
	} {
		got := clientInfoFrom(WithClientInfo(context.Background(), tc.name, tc.version))
		if got != tc.want {
			t.Errorf("WithClientInfo(%q, %q) carries %q, want %q", tc.name, tc.version, got, tc.want)
		}
	}
	if got, want := userAgent(""), "datum-mcp/dev ("+platform+")"; got != want {
		t.Errorf("with no client: userAgent = %q, want %q", got, want)
	}
}
