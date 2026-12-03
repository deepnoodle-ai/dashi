package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/tool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// describedServer runs an HTTP MCP server with the given server
// description, instructions, and tool names.
func describedServer(t *testing.T, description, instructions string, tools ...string) Server {
	t.Helper()
	srv := mcp.NewServer(
		&mcp.Implementation{Name: "described", Version: "1", Description: description},
		&mcp.ServerOptions{Instructions: instructions},
	)
	for _, name := range tools {
		srv.AddTool(
			&mcp.Tool{Name: name, Description: "Run " + name + ".", InputSchema: emptyObject()},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name}}}, nil
			},
		)
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv }, nil,
	))
	t.Cleanup(ts.Close)
	return Server{Type: TypeHTTP, URL: ts.URL}
}

func emptyObject() map[string]any { return map[string]any{"type": "object"} }

// Each server's tools form one namespace named after the configured
// server. Its description is the server's description, else the short
// description of its instructions, else empty (the provider lists the
// tools).
func TestEachServerIsANamespace(t *testing.T) {
	ts := open(t, map[string]Server{
		"crm":       describedServer(t, "Customer records.", "Ignored. Because a description is set.", "lookup"),
		"help desk": describedServer(t, "", "Tickets and replies. Call reopen with a ticket number.", "reopen"),
		"zen":       describedServer(t, "", "", "ping"),
	}, Options{})
	for _, tc := range []struct {
		tool string
		want tool.Namespace
	}{
		{"mcp__crm__lookup", tool.Namespace{Name: "crm", Description: "Customer records."}},
		{"mcp__help_desk__reopen", tool.Namespace{Name: "help_desk", Description: "Tickets and replies."}},
		{"mcp__zen__ping", tool.Namespace{Name: "zen"}},
	} {
		if got := find(t, ts, tc.tool).Definition.Namespace; got != tc.want {
			t.Errorf("%s: namespace %+v, want %+v", tc.tool, got, tc.want)
		}
	}
}

// only is a tool.Toolset of the tools of set that keep accepts.
type only struct {
	set  tool.Toolset
	keep func(name string) bool
}

func (o only) Tools(ctx context.Context) ([]tool.Tool, error) {
	tools, err := o.set.Tools(ctx)
	var out []tool.Tool
	for _, t := range tools {
		if o.keep(t.Definition.Name) {
			out = append(out, t)
		}
	}
	return out, err
}

// WithNamespace replaces a server's namespace, so a part of a large
// server becomes its own namespace (the split mcp.md shows).
func TestWithNamespaceSplitsAServer(t *testing.T) {
	ts := open(t, map[string]Server{
		"github": describedServer(t, "GitHub.", "", "list_issues", "close_issue", "merge_pull_request"),
	}, Options{})
	isIssue := func(name string) bool { return strings.Contains(name, "issue") }
	set := tool.Join(
		tool.DeferLoading(only{ts, isIssue}, tool.WithNamespace("github_issues", "Find, open, and close issues.")),
		tool.DeferLoading(only{ts, func(name string) bool { return !isIssue(name) }}),
	)
	tools, err := set.Tools(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tl := range tools {
		if !tl.Definition.DeferLoading {
			t.Fatalf("%s not deferred", tl.Definition.Name)
		}
		got[tl.Definition.Name] = tl.Definition.Namespace.Name
	}
	want := map[string]string{
		"mcp__github__list_issues":        "github_issues",
		"mcp__github__close_issue":        "github_issues",
		"mcp__github__merge_pull_request": "github",
	}
	for name, ns := range want {
		if got[name] != ns {
			t.Errorf("%s: namespace %q, want %q", name, got[name], ns)
		}
	}
}
