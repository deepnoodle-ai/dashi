package responses

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestNewVideoReadTool(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("default execution is server", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{})
		if err != nil {
			t.Fatalf("NewVideoReadTool default: %v", err)
		}
		if vt.Definition.Name != "video_read" || vt.Definition.Kind != tool.KindProviderTool {
			t.Fatalf("definition = %+v", vt.Definition)
		}
		if vt.Definition.Annotations.ReadOnly == nil || !*vt.Definition.Annotations.ReadOnly {
			t.Fatal("video_read tool should be annotated read-only")
		}
		req, err := client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Tools:    []tool.Definition{vt.Definition},
			Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect video"))},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if len(req.Snapshot().Unverified) != 0 {
			t.Fatalf("unverified = %v, want empty", req.Snapshot().Unverified)
		}
		tools := decodeRequestTools(t, req.Body())
		if len(tools) != 1 || tools[0]["type"] != "video_read" || tools[0]["execution"] != "server" {
			t.Fatalf("tools = %#v", tools)
		}
	})

	for _, exec := range []string{"server", "client"} {
		t.Run("explicit "+exec, func(t *testing.T) {
			vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: exec})
			if err != nil {
				t.Fatalf("NewVideoReadTool(%q): %v", exec, err)
			}
			req, err := client.Prepare(t.Context(), llm.Input{
				Model:    "gpt-6.3-astra",
				Tools:    []tool.Definition{vt.Definition},
				Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect video"))},
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			tools := decodeRequestTools(t, req.Body())
			if len(tools) != 1 || tools[0]["type"] != "video_read" || tools[0]["execution"] != exec {
				t.Fatalf("tools = %#v", tools)
			}
		})
	}

	t.Run("invalid execution rejected", func(t *testing.T) {
		if _, err := NewVideoReadTool(VideoReadToolOptions{Execution: "local"}); err == nil {
			t.Fatal("constructor accepted invalid execution")
		}
		vt, err := NewVideoReadTool(VideoReadToolOptions{})
		if err != nil {
			t.Fatal(err)
		}
		vt.Definition.ProviderTool.Options = json.RawMessage(`{"execution":"local"}`)
		_, err = client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Tools:    []tool.Definition{vt.Definition},
			Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})

	t.Run("wrong name or unknown options rejected", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{})
		if err != nil {
			t.Fatal(err)
		}
		badName := vt.Definition.Clone()
		badName.Name = "custom_video"
		_, err = client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Tools:    []tool.Definition{badName},
			Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)

		badOpt := vt.Definition.Clone()
		badOpt.ProviderTool.Options = json.RawMessage(`{"execution":"server","extra":true}`)
		_, err = client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Tools:    []tool.Definition{badOpt},
			Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})

	t.Run("non-openai destinations reject video_read", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "server"})
		if err != nil {
			t.Fatal(err)
		}
		for _, cfg := range []Config{
			{Provider: "grok", APIKey: "test", Endpoint: xaiEndpoint, CapabilityPolicy: llm.CapabilityAdjust},
			{Provider: "meta", APIKey: "test", Endpoint: "https://api.meta.ai/v1/responses", CapabilityPolicy: llm.CapabilityAdjust},
			{Provider: "custom", APIKey: "test", Endpoint: "https://example.test/v1/responses", CapabilityPolicy: llm.CapabilityAdjust},
		} {
			other, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = other.Prepare(t.Context(), llm.Input{
				Model:    "m",
				Tools:    []tool.Definition{vt.Definition},
				Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
			})
			assertErrorCategory(t, err, llm.ErrorUnsupported)

			// Even a spec stamped with that destination's provider is rejected.
			forged := vt.Definition.Clone()
			forged.ProviderTool.Provider = cfg.Provider
			_, err = other.Prepare(t.Context(), llm.Input{
				Model:    "m",
				Tools:    []tool.Definition{forged},
				Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
			})
			assertErrorCategory(t, err, llm.ErrorUnsupported)
		}
	})

	t.Run("video_read cannot be deferred", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{})
		if err != nil {
			t.Fatal(err)
		}
		vt.Definition.DeferLoading = true
		req, err := client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Tools:    []tool.Definition{vt.Definition},
			Messages: []llm.Message{llm.UserMessage(llm.Text("Inspect"))},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if !slices.Equal(req.Snapshot().DeferLoadingIgnoredTools, []string{"video_read"}) {
			t.Fatalf("DeferLoadingIgnoredTools = %v", req.Snapshot().DeferLoadingIgnoredTools)
		}
	})
}

func TestPrepareVideoReferences(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("server file_id in user message", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "server"})
		if err != nil {
			t.Fatal(err)
		}
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Tools: []tool.Definition{vt.Definition},
			Messages: []llm.Message{
				llm.UserMessage(
					llm.Block(content.VideoBlock(content.Source{
						ID:     "file-abc123",
						Origin: client.FileOrigin(),
					})),
					llm.Text("Where did each shot land?"),
				),
			},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if len(req.Snapshot().Unverified) != 0 {
			t.Fatalf("unverified = %v, want empty", req.Snapshot().Unverified)
		}
		part := firstInputVideoPart(t, req.Body())
		if part["type"] != "input_video_reference" ||
			part["execution"] != "server" ||
			part["file_id"] != "file-abc123" {
			t.Fatalf("video part = %#v", part)
		}
		if _, hasVideoID := part["video_id"]; hasVideoID {
			t.Fatalf("server video part unexpectedly included video_id: %#v", part)
		}
	})

	t.Run("video in tool result is rejected", func(t *testing.T) {
		_, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("Load the rally.")),
				llm.AssistantMessage(llm.Content{
					Kind: llm.ContentToolCall,
					ToolCall: &tool.Call{
						ID:   "call_fetch",
						Name: "fetch_video",
						Args: json.RawMessage(`{}`),
					},
				}),
				llm.UserMessage(llm.Content{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResult{
						CallID: "call_fetch",
						Output: tool.Output{
							Content: []content.Block{
								content.VideoBlock(content.Source{
									ID:     "file-tool-vid",
									Origin: client.FileOrigin(),
								}),
							},
						},
					},
				}),
			},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})

	t.Run("client video_id in user message", func(t *testing.T) {
		vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "client"})
		if err != nil {
			t.Fatal(err)
		}
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Tools: []tool.Definition{vt.Definition},
			Messages: []llm.Message{
				llm.UserMessage(
					llm.Block(ClientVideoBlock("checkout")),
					llm.Text("Summarize checkout."),
				),
			},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if len(req.Snapshot().Unverified) != 0 {
			t.Fatalf("unverified = %v, want empty", req.Snapshot().Unverified)
		}
		part := firstInputVideoPart(t, req.Body())
		if part["type"] != "input_video_reference" ||
			part["execution"] != "client" ||
			part["video_id"] != "checkout" {
			t.Fatalf("video part = %#v", part)
		}
		if _, hasFileID := part["file_id"]; hasFileID {
			t.Fatalf("client video part unexpectedly included file_id: %#v", part)
		}
	})

	t.Run("client video_id works across OpenAI key rotation", func(t *testing.T) {
		rotated, err := New(Config{APIKey: "rotated-key", CapabilityPolicy: llm.CapabilityStrict})
		if err != nil {
			t.Fatal(err)
		}
		req, err := rotated.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Block(ClientVideoBlock("checkout"))),
			},
		})
		if err != nil {
			t.Fatalf("Prepare after key rotation: %v", err)
		}
		part := firstInputVideoPart(t, req.Body())
		if part["execution"] != "client" || part["video_id"] != "checkout" {
			t.Fatalf("video part = %#v", part)
		}
	})

	t.Run("rejections", func(t *testing.T) {
		otherKey, err := New(Config{APIKey: "other-key"})
		if err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name     string
			message  llm.Message
			category llm.ErrorCategory
		}{
			{
				name: "foreign file origin",
				message: llm.UserMessage(llm.Block(content.VideoBlock(content.Source{
					ID:     "file-abc123",
					Origin: otherKey.FileOrigin(),
				}))),
				category: llm.ErrorUnsupported,
			},
			{
				name: "inline raw video bytes",
				message: llm.UserMessage(llm.Block(content.VideoBlock(content.Source{
					Data:     []byte{0, 0, 0, 24, 'f', 't', 'y', 'p'},
					MIMEType: "video/mp4",
				}))),
				category: llm.ErrorUnsupported,
			},
			{
				name: "remote HTTP video URL",
				message: llm.UserMessage(llm.Block(content.VideoBlock(content.Source{
					URL: "https://example.com/rally.mp4",
				}))),
				category: llm.ErrorUnsupported,
			},
			{
				name: "provider-managed video URI",
				message: llm.UserMessage(llm.Block(content.VideoBlock(content.Source{
					URI:      "gs://bucket/rally.mp4",
					MIMEType: "video/mp4",
					Origin:   client.FileOrigin(),
				}))),
				category: llm.ErrorUnsupported,
			},
			{
				name: "video in assistant message",
				message: llm.AssistantMessage(llm.Block(content.VideoBlock(content.Source{
					ID:     "file-abc123",
					Origin: client.FileOrigin(),
				}))),
				category: llm.ErrorUnsupported,
			},
			{
				name:     "empty client video ID",
				message:  llm.UserMessage(llm.Block(ClientVideoBlock(""))),
				category: llm.ErrorInvalidRequest,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := client.Prepare(t.Context(), llm.Input{
					Model:    "gpt-6.3-astra",
					Messages: []llm.Message{tc.message},
				})
				assertErrorCategory(t, err, tc.category)
			})
		}

		// Non-OpenAI destination rejects ClientVideoBlock.
		grok, err := New(Config{
			Provider:         "grok",
			APIKey:           "test",
			Endpoint:         xaiEndpoint,
			CapabilityPolicy: llm.CapabilityAdjust,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = grok.Prepare(t.Context(), llm.Input{
			Model:    "grok-4.7",
			Messages: []llm.Message{llm.UserMessage(llm.Block(ClientVideoBlock("checkout")))},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})
}

func TestPrepareVideoCapabilities(t *testing.T) {
	vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "client"})
	if err != nil {
		t.Fatal(err)
	}
	videoInput := func(model string) llm.Input {
		return llm.Input{
			Model: model,
			Tools: []tool.Definition{vt.Definition},
			Messages: []llm.Message{
				llm.UserMessage(
					llm.Block(ClientVideoBlock("checkout")),
					llm.Text("Describe the video."),
				),
			},
		}
	}

	t.Run("other model unknown under strict and adjust", func(t *testing.T) {
		strict, err := New(Config{APIKey: "test-key", CapabilityPolicy: llm.CapabilityStrict})
		if err != nil {
			t.Fatal(err)
		}
		_, err = strict.Prepare(t.Context(), videoInput("gpt-6.2-astra"))
		assertErrorCategory(t, err, llm.ErrorUnsupported)

		adjust, err := New(Config{APIKey: "test-key", CapabilityPolicy: llm.CapabilityAdjust})
		if err != nil {
			t.Fatal(err)
		}
		req, err := adjust.Prepare(t.Context(), videoInput("gpt-6.2-astra"))
		if err != nil {
			t.Fatalf("Prepare adjust: %v", err)
		}
		unverified := req.Snapshot().Unverified
		if !slices.Contains(unverified, llm.FeatureVideo) ||
			!slices.Contains(unverified, llm.ProviderToolFeature("video_read")) {
			t.Fatalf("unverified = %v, want video and provider_tool:video_read", unverified)
		}
	})

	t.Run("explicitly unsupported model rejected under both policies", func(t *testing.T) {
		info := llm.ModelInfo{
			Capabilities: llm.Capabilities{
				Features: map[llm.Feature]llm.Support{
					llm.FeatureText:                       llm.SupportSupported,
					llm.FeatureTools:                      llm.SupportSupported,
					llm.FeatureVideo:                      llm.SupportUnsupported,
					llm.ProviderToolFeature("video_read"): llm.SupportUnsupported,
				},
			},
			Evidence: llm.ModelEvidence{
				Model:       "no-video",
				API:         API,
				Endpoint:    openAIEndpoint,
				Owner:       "test",
				Source:      "test",
				Method:      llm.EvidenceDocumentation,
				QualifiedAt: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
			},
		}
		for _, policy := range []llm.CapabilityPolicy{llm.CapabilityAdjust, llm.CapabilityStrict} {
			client, err := New(Config{
				APIKey:           "test-key",
				CapabilityPolicy: policy,
				Models:           map[string]llm.ModelInfo{"no-video": info},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Prepare(t.Context(), videoInput("no-video"))
			assertErrorCategory(t, err, llm.ErrorUnsupported)
		}
	})
}

func TestHostedVideoReadDecodeStreamAndReplay(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	wire := codec{origin: client.client.Origin("gpt-6.3-astra")}

	const (
		metaCallJSON = `{"type":"video_metadata_call","id":"vmc_1","call_id":"call_meta","execution":"server","status":"completed","file_id":"file-abc123"}`
		metaOutJSON  = `{"type":"video_metadata_call_output","id":"vmo_1","call_id":"call_meta","execution":"server","status":"completed","output":{"duration_seconds":12,"width":1920,"height":1080,"source_fps":30,"has_audio":true}}`
		readCallJSON = `{"type":"video_read_call","id":"vrc_1","call_id":"call_read_1","execution":"server","status":"completed","file_id":"file-abc123","start_seconds":1,"end_seconds":3,"modalities":["frames","audio"],"frames":{"fps":2,"size":{"width":768,"height":432}},"compression":0.05}`
		readOutJSON  = `{"type":"video_read_call_output","id":"vro_1","call_id":"call_read_1","execution":"server","status":"completed","output":{"frames":[{"timestamp_seconds":1},{"timestamp_seconds":1.5}],"audio":{"start_seconds":1}}}`
		diagCallJSON = `{"type":"video_read_call","id":"vrc_2","call_id":"call_read_2","execution":"server","status":"completed","file_id":"file-abc123","start_seconds":10,"end_seconds":20,"modalities":["frames"]}`
		diagOutJSON  = `{"type":"video_read_call_output","id":"vro_2","call_id":"call_read_2","execution":"server","status":"completed","output":"Requested range exceeds clip duration."}`
		msgJSON      = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"First shot landed at 1.5s."}]}`
	)
	responseJSON := `{"id":"resp_vid_1","object":"response","model":"gpt-6.3-astra","status":"completed","output":[` +
		strings.Join([]string{metaCallJSON, metaOutJSON, readCallJSON, readOutJSON, diagCallJSON, diagOutJSON, msgJSON}, ",") +
		`],"usage":{"input_tokens":1800,"output_tokens":20}}`

	result, err := wire.decode([]byte(responseJSON), llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"})
	if err != nil {
		t.Fatalf("decode hosted video response: %v", err)
	}
	if result.Stop.Kind != llm.StopFinished {
		t.Fatalf("stop = %+v, want finished", result.Stop)
	}
	if result.Usage == nil || len(result.Usage.Requests) != 0 {
		t.Fatalf("usage.requests = %v, want empty (no separate fee for video_read)", result.Usage)
	}
	if len(result.Message.Content) != 7 {
		t.Fatalf("len(content) = %d, want 7", len(result.Message.Content))
	}
	// Verify every hosted item decoded as ProviderToolUse / ProviderToolResult (never ToolCall).
	for i, c := range result.Message.Content {
		if c.ToolCall != nil {
			t.Fatalf("content[%d] became executable client ToolCall: %+v", i, c.ToolCall)
		}
	}
	metaUse := result.Message.Content[0].ProviderToolUse
	metaRes := result.Message.Content[1].ProviderToolResult
	if metaUse == nil || metaUse.ID != "call_meta" || metaUse.Name != VideoMetadataToolName ||
		metaRes == nil || metaRes.CallID != "call_meta" || metaRes.Type != "video_metadata_call_output" {
		t.Fatalf("meta pair = %+v / %+v", metaUse, metaRes)
	}
	readUse := result.Message.Content[2].ProviderToolUse
	readRes := result.Message.Content[3].ProviderToolResult
	if readUse == nil || readUse.ID != "call_read_1" || readUse.Name != VideoReadToolName ||
		!strings.Contains(string(readUse.Input), `"compression":0.05`) ||
		readRes == nil || readRes.CallID != "call_read_1" || readRes.Type != "video_read_call_output" {
		t.Fatalf("read pair = %+v / %+v", readUse, readRes)
	}
	diagRes := result.Message.Content[5].ProviderToolResult
	if diagRes == nil || diagRes.CallID != "call_read_2" ||
		len(diagRes.Output) != 1 || diagRes.Output[0].Text == nil ||
		diagRes.Output[0].Text.Text != "Requested range exceeds clip duration." {
		t.Fatalf("diagnostic output = %+v", diagRes)
	}

	// Verify streaming produces identical items, and interrupted stream keeps in-progress item safely.
	stream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_vid_1","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"video_read_call","id":"vrc_1","call_id":"call_read_1","execution":"server","status":"in_progress"}}`,
		`data: {"type":"response.video_read_call.in_progress","output_index":0,"item_id":"vrc_1"}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":` + readCallJSON + `}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":` + readOutJSON + `}`,
		`data: {"type":"response.output_item.done","output_index":1,"item":` + readOutJSON + `}`,
		`data: {"type":"response.completed","response":` + responseJSON + `}`,
	}, "\n\n") + "\n\n"
	streamed, err := wire.readStream(io.NopCloser(strings.NewReader(stream)), llm.Result{
		Requested: llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"},
	}, nil)
	if err != nil {
		t.Fatalf("readStream hosted video: %v", err)
	}
	if len(streamed.Message.Content) != 7 || streamed.Message.Text() != "First shot landed at 1.5s." {
		t.Fatalf("streamed = %+v", streamed.Message)
	}

	// Interrupted stream before terminal event keeps the completed hosted items.
	interruptedStream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_vid_1","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"video_read_call","id":"vrc_1","call_id":"call_read_1","execution":"server","status":"in_progress"}}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":` + readCallJSON + `}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"video_read_call_output","id":"vro_1","call_id":"call_read_1","execution":"server","status":"in_progress"}}`,
	}, "\n\n") + "\n\n"
	partialResult, err := wire.readStream(io.NopCloser(strings.NewReader(interruptedStream)), llm.Result{}, nil)
	if err == nil || partialResult.Stop.Kind != llm.StopIncomplete {
		t.Fatalf("interrupted stream: err=%v stop=%+v", err, partialResult.Stop)
	}
	if len(partialResult.Message.Content) != 2 ||
		partialResult.Message.Content[0].ProviderToolUse == nil ||
		partialResult.Message.Content[0].Replay.Partial ||
		partialResult.Message.Content[1].ProviderToolResult == nil ||
		!partialResult.Message.Content[1].Replay.Partial {
		t.Fatalf("partial content = %+v", partialResult.Message.Content)
	}

	// Stateless replay preserves exact raw items including compression: 0.05.
	vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "server"})
	if err != nil {
		t.Fatal(err)
	}
	replayReq, err := client.Prepare(t.Context(), llm.Input{
		Model: "gpt-6.3-astra",
		Tools: []tool.Definition{vt.Definition},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(content.VideoBlock(content.Source{ID: "file-abc123", Origin: client.FileOrigin()})),
				llm.Text("Where did each shot land?"),
			),
			result.Message,
			llm.UserMessage(llm.Text("What about the second shot?")),
		},
	})
	if err != nil {
		t.Fatalf("Prepare hosted replay: %v", err)
	}
	var body struct {
		Store   bool              `json:"store"`
		Include []string          `json:"include"`
		Input   []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(replayReq.Body(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Store || !slices.Contains(body.Include, "reasoning.encrypted_content") {
		t.Fatalf("stateless flags = store:%v include:%v", body.Store, body.Include)
	}
	// 2 user parts + 7 assistant items + 1 follow-up user part = 10 items.
	if len(body.Input) != 10 {
		t.Fatalf("len(input) = %d, want 10", len(body.Input))
	}
	assertJSONEqual(t, body.Input[4], json.RawMessage(readCallJSON))
	assertJSONEqual(t, body.Input[5], json.RawMessage(readOutJSON))

	// Handoff to another model with ForeignProviderToolActivity: ProviderToolOmit omits hosted video pairs.
	otherReq, err := client.Prepare(t.Context(), llm.Input{
		Model: "gpt-6.2-astra",
		ContentPolicy: llm.ContentPolicy{
			ForeignProviderToolActivity: llm.ProviderToolOmit,
		},
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("Earlier question")),
			result.Message,
			llm.UserMessage(llm.Text("Follow up")),
		},
	})
	if err != nil {
		t.Fatalf("Prepare handoff with omit: %v", err)
	}
	if strings.Contains(string(otherReq.Body()), "video_read_call") {
		t.Fatalf("hosted video items were not omitted on handoff: %s", otherReq.Body())
	}
}

func TestClientVideoReadMultiTurnStatelessFlow(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	wire := codec{origin: client.client.Origin("gpt-6.3-astra")}
	vt, err := NewVideoReadTool(VideoReadToolOptions{Execution: "client"})
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1 model output: client video_metadata_call.
	const metaCallJSON = `{"type":"video_metadata_call","id":"vmc_1","call_id":"call_meta","execution":"client","status":"completed","video_id":"checkout"}`
	resp1Raw := `{"id":"resp_1","object":"response","model":"gpt-6.3-astra","status":"completed","output":[` + metaCallJSON + `],"usage":{"input_tokens":50,"output_tokens":10}}`
	resp1, err := wire.decode([]byte(resp1Raw), llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"})
	if err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1.Stop.Kind != llm.StopToolUse || len(resp1.Message.Content) != 1 || resp1.Message.Content[0].ToolCall == nil {
		t.Fatalf("resp1 = stop:%+v content:%+v", resp1.Stop, resp1.Message.Content)
	}
	metaCall, err := ParseVideoMetadataCall(*resp1.Message.Content[0].ToolCall)
	if err != nil || metaCall.VideoID != "checkout" {
		t.Fatalf("ParseVideoMetadataCall = %+v, %v", metaCall, err)
	}

	// Caller prepares Turn 2 with VideoMetadataOutput.
	metaToolOut, err := VideoMetadataOutput{
		DurationSeconds: 12,
		Width:           1920,
		Height:          1080,
		SourceFPS:       30,
		HasAudio:        true,
	}.ToolOutput()
	if err != nil {
		t.Fatalf("VideoMetadataOutput.ToolOutput: %v", err)
	}
	history := []llm.Message{
		llm.UserMessage(
			llm.Block(ClientVideoBlock("checkout")),
			llm.Text("What happened between 1 and 3 seconds?"),
		),
		resp1.Message,
		llm.UserMessage(llm.Content{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResult{CallID: "call_meta", Output: metaToolOut},
		}),
	}
	req2, err := client.Prepare(t.Context(), llm.Input{
		Model:    "gpt-6.3-astra",
		Tools:    []tool.Definition{vt.Definition},
		Messages: history,
	})
	if err != nil {
		t.Fatalf("Prepare Turn 2: %v", err)
	}
	var body2 struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(req2.Body(), &body2); err != nil {
		t.Fatal(err)
	}
	// [0]: video ref, [1]: text, [2]: replayed video_metadata_call, [3]: video_metadata_call_output.
	if len(body2.Input) != 4 {
		t.Fatalf("turn 2 len(input) = %d, want 4", len(body2.Input))
	}
	assertJSONEqual(t, body2.Input[2], json.RawMessage(metaCallJSON))
	assertJSONEqual(t, body2.Input[3], json.RawMessage(`{
		"type":"video_metadata_call_output",
		"execution":"client",
		"call_id":"call_meta",
		"output":{"duration_seconds":12,"width":1920,"height":1080,"source_fps":30,"has_audio":true}
	}`))

	// Turn 2 model output: client video_read_call (streamed!).
	const readCallJSON = `{"type":"video_read_call","id":"vrc_123","call_id":"call_123","execution":"client","status":"completed","video_id":"checkout","start_seconds":1,"end_seconds":3,"modalities":["frames","audio"],"frames":{"fps":2,"size":{"width":768,"height":432},"crop":{"x":0,"y":0,"width":1920,"height":1080}},"compression":0.05}`
	resp2Raw := `{"id":"resp_2","object":"response","model":"gpt-6.3-astra","status":"completed","output":[` + readCallJSON + `],"usage":{"input_tokens":80,"output_tokens":15}}`
	stream2 := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_2","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"video_read_call","id":"vrc_123","execution":"client","status":"in_progress"}}`,
		`data: {"type":"response.output_item.done","output_index":0,"item":` + readCallJSON + `}`,
		`data: {"type":"response.completed","response":` + resp2Raw + `}`,
	}, "\n\n") + "\n\n"
	resp2, err := wire.readStream(io.NopCloser(strings.NewReader(stream2)), llm.Result{
		Requested: llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"},
	}, nil)
	if err != nil {
		t.Fatalf("readStream resp2: %v", err)
	}
	if resp2.Stop.Kind != llm.StopToolUse || len(resp2.Message.Content) != 1 || resp2.Message.Content[0].ToolCall == nil {
		t.Fatalf("resp2 = stop:%+v content:%+v", resp2.Stop, resp2.Message.Content)
	}
	readCall, err := ParseVideoReadCall(*resp2.Message.Content[0].ToolCall)
	if err != nil {
		t.Fatalf("ParseVideoReadCall: %v", err)
	}
	if readCall.VideoID != "checkout" ||
		readCall.StartSeconds != 1 ||
		readCall.EndSeconds != 3 ||
		!slices.Equal(readCall.Modalities, []string{"frames", "audio"}) ||
		readCall.Frames == nil || readCall.Frames.FPS != 2 ||
		readCall.Frames.Size == nil || readCall.Frames.Size.Width != 768 || readCall.Frames.Size.Height != 432 ||
		len(readCall.Frames.Crop) == 0 ||
		readCall.Compression == nil || *readCall.Compression != 0.05 {
		t.Fatalf("readCall = %+v", readCall)
	}

	// Caller prepares Turn 3 with JPEG + PNG frames and WAV audio via raw Data bytes.
	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00}
	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	readToolOut, err := VideoReadOutput{
		Frames: []VideoReadFrame{
			{TimestampSeconds: 1, Data: jpegBytes},
			{TimestampSeconds: 1.5, Data: pngBytes},
		},
		Audio: &VideoReadAudio{
			StartSeconds: 1,
			Data:         wavBytes,
		},
	}.ToolOutput()
	if err != nil {
		t.Fatalf("VideoReadOutput.ToolOutput: %v", err)
	}
	history = append(history,
		resp2.Message,
		llm.UserMessage(llm.Content{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResult{CallID: "call_123", Output: readToolOut},
		}),
	)
	req3, err := client.Prepare(t.Context(), llm.Input{
		Model:    "gpt-6.3-astra",
		Tools:    []tool.Definition{vt.Definition},
		Messages: history,
	})
	if err != nil {
		t.Fatalf("Prepare Turn 3: %v", err)
	}
	var body3 struct {
		Store   bool              `json:"store"`
		Include []string          `json:"include"`
		Input   []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(req3.Body(), &body3); err != nil {
		t.Fatal(err)
	}
	if body3.Store || !slices.Contains(body3.Include, "reasoning.encrypted_content") {
		t.Fatalf("turn 3 stateless flags = store:%v include:%v", body3.Store, body3.Include)
	}
	if len(body3.Input) != 6 {
		t.Fatalf("turn 3 len(input) = %d, want 6", len(body3.Input))
	}
	assertJSONEqual(t, body3.Input[4], json.RawMessage(readCallJSON))
	wantReadOut := map[string]any{
		"type":      "video_read_call_output",
		"execution": "client",
		"call_id":   "call_123",
		"status":    "completed",
		"output": map[string]any{
			"frames": []any{
				map[string]any{
					"timestamp_seconds": 1,
					"image_url":         "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpegBytes),
				},
				map[string]any{
					"timestamp_seconds": 1.5,
					"image_url":         "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
				},
			},
			"audio": map[string]any{
				"start_seconds": 1,
				"audio_url":     "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wavBytes),
			},
		},
	}
	wantReadOutJSON, _ := json.Marshal(wantReadOut)
	assertJSONEqual(t, body3.Input[5], wantReadOutJSON)
}

func TestClientVideoCallEdgeCases(t *testing.T) {
	client, err := New(Config{APIKey: "test-key", CapabilityPolicy: llm.CapabilityStrict})
	if err != nil {
		t.Fatal(err)
	}
	wire := codec{origin: client.client.Origin("gpt-6.3-astra")}

	t.Run("interrupted stream with in_progress client call does not emit ToolCall", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"video_read_call","id":"vrc_1","call_id":"call_1","execution":"client","status":"in_progress"}}`,
		}, "\n\n") + "\n\n"
		res, err := wire.readStream(io.NopCloser(strings.NewReader(stream)), llm.Result{}, nil)
		if err == nil || res.Stop.Kind != llm.StopIncomplete {
			t.Fatalf("interrupted stream: err=%v stop=%+v", err, res.Stop)
		}
		if len(res.Message.Content) != 1 || res.Message.Content[0].ToolCall != nil ||
			res.Message.Content[0].Opaque == nil || !res.Message.Content[0].Opaque.Partial {
			t.Fatalf("in_progress client call decoded as %+v, want partial opaque", res.Message.Content)
		}
	})

	t.Run("interrupted stream with in_progress call omitting execution stays partial opaque", func(t *testing.T) {
		// OpenAI's real response.output_item.added event for video_read_call
		// omits execution while status is in_progress.
		stream := strings.Join([]string{
			`data: {"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-6.3-astra","status":"in_progress","output":[]}}`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"video_read_call","id":"vrc_1","call_id":"call_1","status":"in_progress"}}`,
		}, "\n\n") + "\n\n"
		res, err := wire.readStream(io.NopCloser(strings.NewReader(stream)), llm.Result{}, nil)
		if err == nil || res.Stop.Kind != llm.StopIncomplete {
			t.Fatalf("interrupted stream: err=%v stop=%+v", err, res.Stop)
		}
		if len(res.Message.Content) != 1 || res.Message.Content[0].ToolCall != nil ||
			res.Message.Content[0].ProviderToolUse != nil ||
			res.Message.Content[0].Opaque == nil || !res.Message.Content[0].Opaque.Partial {
			t.Fatalf("in_progress call without execution decoded as %+v, want partial opaque", res.Message.Content)
		}
	})

	t.Run("completed response with incomplete client call fails protocol", func(t *testing.T) {
		raw := `{"id":"resp_1","object":"response","model":"gpt-6.3-astra","status":"completed","output":[{"type":"video_read_call","id":"vrc_1","execution":"client","status":"completed","video_id":"checkout"}]}`
		_, err := wire.decode([]byte(raw), llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"})
		assertErrorCategory(t, err, llm.ErrorProtocol)
	})

	t.Run("unknown execution stays opaque", func(t *testing.T) {
		raw := `{"id":"resp_1","object":"response","model":"gpt-6.3-astra","status":"completed","output":[{"type":"video_read_call","id":"vrc_1","call_id":"call_1","execution":"edge","status":"completed"}]}`
		res, err := wire.decode([]byte(raw), llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"})
		if err != nil {
			t.Fatalf("decode unknown execution: %v", err)
		}
		if len(res.Message.Content) != 1 || res.Message.Content[0].Opaque == nil || res.Message.Content[0].Opaque.Partial {
			t.Fatalf("content = %+v, want non-partial opaque", res.Message.Content)
		}
	})

	t.Run("regular function tool named video_read still uses function_call_output", func(t *testing.T) {
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("Run local video_read")),
				llm.AssistantMessage(llm.Content{
					Kind: llm.ContentToolCall,
					ToolCall: &tool.Call{
						ID:   "call_fn_1",
						Name: "video_read",
						Args: json.RawMessage(`{"path":"local.mp4"}`),
					},
				}),
				llm.UserMessage(llm.Content{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResult{
						CallID: "call_fn_1",
						Output: tool.TextOutput("done"),
					},
				}),
			},
		})
		if err != nil {
			t.Fatalf("Prepare regular function tool: %v", err)
		}
		var body struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(req.Body(), &body); err != nil {
			t.Fatal(err)
		}
		last := body.Input[len(body.Input)-1]
		if last["type"] != "function_call_output" {
			t.Fatalf("last input item = %#v, want function_call_output", last)
		}
	})
}

func TestClientVideoOutputVariantsAndValidation(t *testing.T) {
	client, err := New(Config{APIKey: "test-key", CapabilityPolicy: llm.CapabilityStrict})
	if err != nil {
		t.Fatal(err)
	}
	wire := codec{origin: client.client.Origin("gpt-6.3-astra")}

	jpegURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xFF, 0xD8, 0xFF, 0xD9})
	m4aBytes := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A mp42")
	m4aURL := "data:audio/mp4;base64," + base64.StdEncoding.EncodeToString(m4aBytes)

	prepareClientResult := func(t *testing.T, callRaw string, res llm.ToolResult) (map[string]any, error) {
		t.Helper()
		decoded, err := wire.decode([]byte(`{"id":"r1","object":"response","model":"gpt-6.3-astra","status":"completed","output":[`+callRaw+`]}`), llm.ModelRef{Provider: "openai", Model: "gpt-6.3-astra"})
		if err != nil {
			t.Fatal(err)
		}
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Block(ClientVideoBlock("v1"))),
				decoded.Message,
				llm.UserMessage(llm.Content{Kind: llm.ContentToolResult, ToolResult: &res}),
			},
		})
		if err != nil {
			return nil, err
		}
		var body struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(req.Body(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Input[len(body.Input)-1], nil
	}

	const (
		readCallRaw = `{"type":"video_read_call","id":"vrc_1","call_id":"call_1","execution":"client","status":"completed","video_id":"v1","start_seconds":0,"end_seconds":2}`
		metaCallRaw = `{"type":"video_metadata_call","id":"vmc_1","call_id":"call_m","execution":"client","status":"completed","video_id":"v1"}`
	)

	t.Run("frames only at timestamp 0 omits audio", func(t *testing.T) {
		out, err := VideoReadOutput{
			Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: jpegURL}},
		}.ToolOutput()
		if err != nil {
			t.Fatal(err)
		}
		item, err := prepareClientResult(t, readCallRaw, llm.ToolResult{CallID: "call_1", Output: out})
		if err != nil {
			t.Fatal(err)
		}
		outputObj, ok := item["output"].(map[string]any)
		if !ok {
			t.Fatalf("output = %#v", item["output"])
		}
		if _, hasAudio := outputObj["audio"]; hasAudio {
			t.Fatalf("silent frame output unexpectedly included audio: %#v", outputObj)
		}
		frames := outputObj["frames"].([]any)
		if len(frames) != 1 || frames[0].(map[string]any)["timestamp_seconds"] != float64(0) {
			t.Fatalf("frames = %#v", frames)
		}
	})

	t.Run("audio only M4A at start 0 omits frames", func(t *testing.T) {
		for name, mimeType := range map[string]string{
			"explicit audio/x-m4a": "audio/x-m4a",
			"detected untyped m4a": "",
		} {
			t.Run(name, func(t *testing.T) {
				out, err := VideoReadOutput{
					Audio: &VideoReadAudio{StartSeconds: 0, Data: m4aBytes, MIMEType: mimeType},
				}.ToolOutput()
				if err != nil {
					t.Fatal(err)
				}
				item, err := prepareClientResult(t, readCallRaw, llm.ToolResult{CallID: "call_1", Output: out})
				if err != nil {
					t.Fatal(err)
				}
				outputObj := item["output"].(map[string]any)
				if _, hasFrames := outputObj["frames"]; hasFrames {
					t.Fatalf("audio-only output unexpectedly included frames: %#v", outputObj)
				}
				audio := outputObj["audio"].(map[string]any)
				if audio["start_seconds"] != float64(0) || audio["audio_url"] != m4aURL {
					t.Fatalf("audio = %#v", audio)
				}
			})
		}
	})

	t.Run("diagnostic strings for unavailable media", func(t *testing.T) {
		// Via VideoReadOutput{Error: ...}
		out, err := VideoReadOutput{Error: "Interval too large; request a shorter range."}.ToolOutput()
		if err != nil {
			t.Fatal(err)
		}
		item, err := prepareClientResult(t, readCallRaw, llm.ToolResult{CallID: "call_1", Output: out})
		if err != nil {
			t.Fatal(err)
		}
		if item["status"] != "completed" || item["output"] != "Interval too large; request a shorter range." {
			t.Fatalf("diagnostic item = %#v", item)
		}

		// Via VideoReadOutput{Error: "{braced}"}
		braced, err := VideoReadOutput{Error: "{braced} diagnostic"}.ToolOutput()
		if err != nil {
			t.Fatal(err)
		}
		item, err = prepareClientResult(t, readCallRaw, llm.ToolResult{CallID: "call_1", Output: braced})
		if err != nil {
			t.Fatal(err)
		}
		if item["output"] != "{braced} diagnostic" {
			t.Fatalf("braced diagnostic item = %#v", item)
		}

		// Via IsError: true
		item, err = prepareClientResult(t, readCallRaw, llm.ToolResult{
			CallID:  "call_1",
			Output:  tool.TextOutput("Clip unavailable."),
			IsError: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if item["type"] != "video_read_call_output" || item["status"] != "completed" || item["output"] != "Clip unavailable." {
			t.Fatalf("is_error item = %#v", item)
		}

		// Metadata with has_audio: false and metadata diagnostic error
		metaSilent, err := VideoMetadataOutput{
			DurationSeconds: 5.5,
			Width:           640,
			Height:          360,
			SourceFPS:       24,
			HasAudio:        false,
		}.ToolOutput()
		if err != nil {
			t.Fatal(err)
		}
		item, err = prepareClientResult(t, metaCallRaw, llm.ToolResult{CallID: "call_m", Output: metaSilent})
		if err != nil {
			t.Fatal(err)
		}
		if _, hasStatus := item["status"]; hasStatus {
			t.Fatalf("metadata output unexpectedly set status: %#v", item)
		}
		metaObj := item["output"].(map[string]any)
		if metaObj["has_audio"] != false {
			t.Fatalf("has_audio = %#v, want false", metaObj["has_audio"])
		}

		metaErr, err := VideoMetadataOutput{Error: "Video ID not found."}.ToolOutput()
		if err != nil {
			t.Fatal(err)
		}
		item, err = prepareClientResult(t, metaCallRaw, llm.ToolResult{CallID: "call_m", Output: metaErr})
		if err != nil {
			t.Fatal(err)
		}
		if item["output"] != "Video ID not found." {
			t.Fatalf("metadata diagnostic item = %#v", item)
		}
	})

	t.Run("invalid outputs rejected", func(t *testing.T) {
		badReads := []struct {
			name string
			out  VideoReadOutput
		}{
			{"empty", VideoReadOutput{}},
			{"whitespace-only error", VideoReadOutput{Error: "   \t\n"}},
			{"both media and error", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: jpegURL}},
				Error:  "nope",
			}},
			{"duplicate timestamps", VideoReadOutput{
				Frames: []VideoReadFrame{
					{TimestampSeconds: 1, ImageURL: jpegURL},
					{TimestampSeconds: 1, ImageURL: jpegURL},
				},
			}},
			{"decreasing timestamps", VideoReadOutput{
				Frames: []VideoReadFrame{
					{TimestampSeconds: 2, ImageURL: jpegURL},
					{TimestampSeconds: 1, ImageURL: jpegURL},
				},
			}},
			{"negative timestamp", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: -0.1, ImageURL: jpegURL}},
			}},
			{"NaN timestamp", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: math.NaN(), ImageURL: jpegURL}},
			}},
			{"unsupported frame MIME webp", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, Data: []byte("RIFF\x00\x00\x00\x00WEBP"), MIMEType: "image/webp"}},
			}},
			{"unsupported frame URL MIME", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: "data:image/gif;base64,R0lGODlh"}},
			}},
			{"both frame ImageURL and Data", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: jpegURL, Data: []byte{1, 2, 3}}},
			}},
			{"invalid base64 frame URL", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: "data:image/jpeg;base64,!!!"}},
			}},
			{"whitespace in base64 frame URL", VideoReadOutput{
				Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: "data:image/jpeg;base64,AAAA\nBBBB"}},
			}},
			{"unsupported audio MIME mp3", VideoReadOutput{
				Audio: &VideoReadAudio{StartSeconds: 0, Data: []byte("ID3\x04\x00"), MIMEType: "audio/mpeg"},
			}},
			{"unsupported audio MIME pcm", VideoReadOutput{
				Audio: &VideoReadAudio{StartSeconds: 0, Data: []byte{0, 1, 2, 3}, MIMEType: "audio/pcm"},
			}},
			{"negative audio start", VideoReadOutput{
				Audio: &VideoReadAudio{StartSeconds: -1, AudioURL: m4aURL},
			}},
		}
		for _, tc := range badReads {
			t.Run("read/"+tc.name, func(t *testing.T) {
				if _, err := tc.out.ToolOutput(); err == nil {
					t.Fatalf("accepted invalid VideoReadOutput: %+v", tc.out)
				}
			})
		}

		badMeta := []struct {
			name string
			out  VideoMetadataOutput
		}{
			{"zero duration", VideoMetadataOutput{DurationSeconds: 0, Width: 100, Height: 100, SourceFPS: 30}},
			{"negative width", VideoMetadataOutput{DurationSeconds: 1, Width: -1, Height: 100, SourceFPS: 30}},
			{"zero fps", VideoMetadataOutput{DurationSeconds: 1, Width: 100, Height: 100, SourceFPS: 0}},
			{"whitespace-only error", VideoMetadataOutput{Error: "  \n"}},
			{"both metadata and error", VideoMetadataOutput{DurationSeconds: 1, Width: 100, Height: 100, SourceFPS: 30, Error: "err"}},
		}
		for _, tc := range badMeta {
			t.Run("meta/"+tc.name, func(t *testing.T) {
				if _, err := tc.out.ToolOutput(); err == nil {
					t.Fatalf("accepted invalid VideoMetadataOutput: %+v", tc.out)
				}
			})
		}

		// Malformed JSON object or non-text block rejected at Prepare.
		_, err := prepareClientResult(t, readCallRaw, llm.ToolResult{
			CallID: "call_1",
			Output: tool.TextOutput(`{"frames":"not-an-array"}`),
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)

		_, err = prepareClientResult(t, readCallRaw, llm.ToolResult{
			CallID: "call_1",
			Output: tool.Output{Content: []content.Block{content.ImageBlock(content.Source{URL: "https://example.com/a.jpg"})}},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)

		_, err = prepareClientResult(t, metaCallRaw, llm.ToolResult{
			CallID: "call_m",
			Output: tool.TextOutput(`{"duration_seconds":-5,"width":100,"height":100,"source_fps":30}`),
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})
}

func TestVideoReadSizeLimits(t *testing.T) {
	t.Run("frame image 50 MiB raw limit", func(t *testing.T) {
		over := make([]byte, maxVideoFrameBytes+1)
		over[0], over[1], over[2] = 0xFF, 0xD8, 0xFF
		if err := (VideoReadOutput{
			Frames: []VideoReadFrame{{TimestampSeconds: 0, Data: over, MIMEType: "image/jpeg"}},
		}).Validate(); err == nil {
			t.Fatal("accepted raw frame over 50 MiB")
		}

		// Prebuilt base64 data URL decoding to 50 MiB + 1 byte is rejected without full allocation.
		hugePayload := strings.Repeat("AAAA", (maxVideoFrameBytes/3)+2)
		if err := (VideoReadOutput{
			Frames: []VideoReadFrame{{TimestampSeconds: 0, ImageURL: "data:image/jpeg;base64," + hugePayload}},
		}).Validate(); err == nil {
			t.Fatal("accepted ImageURL frame decoding over 50 MiB")
		}
	})

	t.Run("audio data URL 50 MiB limit", func(t *testing.T) {
		const maxWAVRawBytes = (maxInlineAudioDataURLBytes - len("data:audio/wav;base64,")) / 4 * 3
		over := make([]byte, maxWAVRawBytes+1)
		if err := (VideoReadOutput{
			Audio: &VideoReadAudio{StartSeconds: 0, Data: over, MIMEType: "audio/wav"},
		}).Validate(); err == nil {
			t.Fatal("accepted audio Data producing data URL over 50 MiB")
		}

		overURL := "data:audio/wav;base64," + strings.Repeat("A", maxInlineAudioDataURLBytes-len("data:audio/wav;base64,")+1)
		if err := (VideoReadOutput{
			Audio: &VideoReadAudio{StartSeconds: 0, AudioURL: overURL},
		}).Validate(); err == nil {
			t.Fatal("accepted AudioURL over 50 MiB")
		}
	})

	t.Run("countInlineMediaDataURLBytes sums frames, audio, and messages", func(t *testing.T) {
		readItem := map[string]any{
			"type": "video_read_call_output",
			"output": videoReadWireOutput{
				Frames: []videoReadWireFrame{
					{TimestampSeconds: 0, ImageURL: "data:image/jpeg;base64,AAAA"},
				},
				Audio: &videoReadWireAudio{
					StartSeconds: 0,
					AudioURL:     "data:audio/wav;base64,BBBB",
				},
			},
		}
		want := int64(len("data:image/jpeg;base64,AAAA") + len("data:audio/wav;base64,BBBB"))
		if got := countInlineMediaDataURLBytes(readItem); got != want {
			t.Fatalf("countInlineMediaDataURLBytes = %d, want %d", got, want)
		}
	})
}

func decodeRequestTools(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var body struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	return body.Tools
}

func firstInputVideoPart(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body struct {
		Input []struct {
			Type    string           `json:"type"`
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	for _, item := range body.Input {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			if part["type"] == "input_video_reference" {
				return part
			}
		}
	}
	t.Fatalf("no input_video_reference part found in %s", raw)
	return nil
}

func assertJSONEqual(t *testing.T, gotRaw, wantRaw json.RawMessage) {
	t.Helper()
	var got, want any
	dg := json.NewDecoder(bytes.NewReader(gotRaw))
	dw := json.NewDecoder(bytes.NewReader(wantRaw))
	dg.UseNumber()
	dw.UseNumber()
	if err := dg.Decode(&got); err != nil {
		t.Fatalf("decode got JSON %s: %v", gotRaw, err)
	}
	if err := dw.Decode(&want); err != nil {
		t.Fatalf("decode want JSON %s: %v", wantRaw, err)
	}
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("JSON mismatch:\n got: %s\nwant: %s", gb, wb)
	}
}
