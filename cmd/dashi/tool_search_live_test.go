//go:build live

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/tool"
)

// CLI tool search qualification (docs/prds/cli-tool-search.md). Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live . \
// -run TestLiveCLIToolSearch -v
// Haiku 5.5, a few small paid calls: the same request with 30 MCP-style
// tools behind the CLI's tool search setting, on and off.
func TestLiveCLIToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("ANTHROPIC_API_KEY is not set")
	}
	const model = "claude-haiku-5-5"
	tools := liveGitHubTools(t)
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			client, err := messages.New(messages.Config{APIKey: key})
			if err != nil {
				t.Fatal(err)
			}
			runner := dashi.Runner{Client: client, Tools: mcpToolSearch{set: tools, defers: func(string) bool { return on }}}
			out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent: dashi.Agent{Model: model, Instructions: "You help with GitHub. Use the tools."},
				Input: []llm.Message{llm.UserMessage(llm.Text(
					"Open an issue in acme/web titled \"Login button broken\" saying the button does nothing on Safari."))},
			})
			if err != nil {
				t.Fatal(err)
			}
			var called []string
			for _, s := range out.Turn.Steps {
				switch {
				case s.Kind == dashi.StepModelCallFinished && s.Model != nil && s.Model.Result != nil:
					u := s.Model.Result.Usage
					searches := 0
					for _, part := range s.Model.Result.Message.Content {
						if part.ProviderToolResult != nil && part.ProviderToolResult.IsToolSearch() {
							searches++
						}
					}
					t.Logf("call %s: input %d (cache read %d, write %d), output %d, searches %d",
						s.Model.ModelCallID, u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.OutputTokens, searches)
				case s.Kind == dashi.StepModelCallStarted && s.Model != nil:
					t.Logf("start %s: tool search %q, loaded %q", s.Model.ModelCallID, s.Model.ToolSearch, s.Model.LoadedTools)
				case s.Kind == dashi.StepToolFinished:
					called = append(called, s.Tool.Call.Name)
				}
			}
			t.Logf("stop %s, called %q, spend %s", out.Stop.Kind, called, out.Spend)
			if !slices.Contains(called, "mcp__github__create_issue") {
				t.Fatalf("create_issue was not called: %q", called)
			}
		})
	}
}

// liveGitHubTools returns 30 MCP-style tools of a github server, each with
// a description and a small schema, that answer with a canned result.
func liveGitHubTools(t *testing.T) tool.List {
	t.Helper()
	type args struct {
		Owner string `json:"owner" jsonschema:"Repository owner, a user or organization."`
		Repo  string `json:"repo" jsonschema:"Repository name."`
		Title string `json:"title,omitempty" jsonschema:"Title, when the action creates or edits something."`
		Body  string `json:"body,omitempty" jsonschema:"Body text in Markdown, when the action creates or edits something."`
		Ref   string `json:"ref,omitempty" jsonschema:"Branch, tag, commit SHA, or item number the action works on."`
	}
	names := map[string]string{
		"create_issue":          "Create a new issue in a GitHub repository.",
		"get_issue":             "Get the details of one issue in a repository.",
		"update_issue":          "Edit the title, body, state, or labels of an issue.",
		"list_issues":           "List issues in a repository, with filters for state and labels.",
		"search_issues":         "Search issues and pull requests across GitHub with the search syntax.",
		"add_issue_comment":     "Add a comment to an issue or pull request.",
		"list_issue_comments":   "List the comments on an issue.",
		"create_pull_request":   "Open a pull request from one branch into another.",
		"get_pull_request":      "Get the details of one pull request.",
		"list_pull_requests":    "List pull requests in a repository.",
		"merge_pull_request":    "Merge an open pull request.",
		"update_pull_request":   "Edit the title, body, or base branch of a pull request.",
		"get_pull_request_diff": "Get the diff of a pull request.",
		"request_reviewers":     "Request reviews on a pull request from users or teams.",
		"create_review":         "Submit a review on a pull request: approve, comment, or request changes.",
		"list_commits":          "List the commits of a branch.",
		"get_commit":            "Get one commit with its changed files.",
		"create_branch":         "Create a branch from another branch or commit.",
		"list_branches":         "List the branches of a repository.",
		"get_file_contents":     "Get the contents of a file or directory at a ref.",
		"create_or_update_file": "Create or update one file with a commit.",
		"delete_file":           "Delete one file with a commit.",
		"search_code":           "Search code across GitHub repositories.",
		"search_repositories":   "Search GitHub repositories by name, topic, or language.",
		"create_repository":     "Create a new repository for the user or an organization.",
		"fork_repository":       "Fork a repository to the user or an organization.",
		"list_releases":         "List the releases of a repository.",
		"create_release":        "Create a release from a tag.",
		"list_workflow_runs":    "List GitHub Actions workflow runs of a repository.",
		"rerun_workflow":        "Re-run a failed GitHub Actions workflow run.",
	}
	var out tool.List
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range names {
			if !yield(name) {
				return
			}
		}
	}) {
		f, err := tool.Func("mcp__github__"+name, names[name], func(_ context.Context, call tool.Call, a args) (tool.Outcome, error) {
			return tool.Succeeded(fmt.Sprintf("%s done for %s/%s", name, a.Owner, a.Repo)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}
