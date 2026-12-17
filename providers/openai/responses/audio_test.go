package responses

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestPrepareAudioFileID(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	origin := client.client.Origin("gpt-6.3-astra")

	t.Run("user message", func(t *testing.T) {
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(
					llm.Block(content.AudioBlock(content.Source{
						ID:     "file-abc123",
						Origin: origin,
					})),
					llm.Text("What happened?"),
				),
			},
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		part := firstInputAudioPart(t, req.Body())
		if part["type"] != "input_audio" || part["file_id"] != "file-abc123" {
			t.Fatalf("audio part = %#v", part)
		}
		if _, hasURL := part["audio_url"]; hasURL {
			t.Fatalf("file_id part unexpectedly included audio_url: %#v", part)
		}
		if _, hasFormat := part["format"]; hasFormat {
			t.Fatalf("file_id part unexpectedly included format: %#v", part)
		}
	})

	t.Run("tool result", func(t *testing.T) {
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("Fetch the recording.")),
				llm.AssistantMessage(llm.Content{
					Kind: llm.ContentToolCall,
					ToolCall: &tool.Call{
						ID:   "call_1",
						Name: "fetch_audio",
						Args: json.RawMessage(`{}`),
					},
				}),
				{
					Role: llm.RoleUser,
					Content: []llm.Content{{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResult{
							CallID: "call_1",
							Output: tool.Output{
								Content: []content.Block{
									content.AudioBlock(content.Source{
										ID:     "file-tool1",
										Origin: origin,
									}),
									content.TextBlock("clip loaded"),
								},
							},
						},
					}},
				},
			},
		})
		if err != nil {
			t.Fatalf("Prepare tool result audio: %v", err)
		}
		part := firstToolOutputAudioPart(t, req.Body())
		if part["type"] != "input_audio" || part["file_id"] != "file-tool1" {
			t.Fatalf("tool output audio part = %#v", part)
		}
	})

	t.Run("foreign file origin rejected", func(t *testing.T) {
		other, err := New(Config{APIKey: "other-key"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
					ID:     "file-abc123",
					Origin: other.client.Origin("gpt-6.3-astra"),
				}))),
			},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})

	t.Run("raw PCM file ID rejected", func(t *testing.T) {
		_, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
					ID:       "file-pcm1",
					MIMEType: "audio/pcm",
					Origin:   origin,
				}))),
			},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})
}

func TestPrepareAudioInlineContainers(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	mp3Bytes := []byte("ID3\x04\x00\x00\x00\x00\x00\x00")
	oggBytes := []byte("OggS\x00\x02\x00\x00")
	webmBytes := []byte("\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01")
	m4aBytes := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A mp42")

	cases := []struct {
		name     string
		data     []byte
		mimeType string
		format   *content.AudioFormat
		wantMIME string
	}{
		{name: "wav", data: wavBytes, mimeType: "audio/wav", wantMIME: "audio/wav"},
		{name: "mp3", data: mp3Bytes, mimeType: "audio/mpeg", wantMIME: "audio/mpeg"},
		{name: "m4a", data: m4aBytes, mimeType: "audio/mp4", wantMIME: "audio/mp4"},
		{name: "webm", data: webmBytes, mimeType: "audio/webm", wantMIME: "audio/webm"},
		{name: "ogg", data: oggBytes, mimeType: "audio/ogg", wantMIME: "audio/ogg"},
		{name: "wav alias audio/wave", data: wavBytes, mimeType: "audio/wave", wantMIME: "audio/wav"},
		{name: "wav alias audio/x-wav", data: wavBytes, mimeType: "audio/x-wav", wantMIME: "audio/wav"},
		{name: "mp3 alias audio/mp3", data: mp3Bytes, mimeType: "audio/mp3", wantMIME: "audio/mpeg"},
		{name: "m4a alias audio/x-m4a", data: m4aBytes, mimeType: "audio/x-m4a", wantMIME: "audio/mp4"},
		{name: "m4a alias video/mp4", data: m4aBytes, mimeType: "video/mp4", wantMIME: "audio/mp4"},
		{name: "ogg alias application/ogg", data: oggBytes, mimeType: "application/ogg", wantMIME: "audio/ogg"},
		{name: "ogg with codec param", data: oggBytes, mimeType: "audio/ogg; codecs=opus", wantMIME: "audio/ogg"},
		{name: "detected wav", data: wavBytes, mimeType: "", wantMIME: "audio/wav"},
		{name: "detected mp3", data: mp3Bytes, mimeType: "", wantMIME: "audio/mpeg"},
		{name: "detected m4a", data: m4aBytes, mimeType: "", wantMIME: "audio/mp4"},
		{name: "detected ogg", data: oggBytes, mimeType: "", wantMIME: "audio/ogg"},
		{name: "detected webm", data: webmBytes, mimeType: "", wantMIME: "audio/webm"},
		{
			name:     "wav with format metadata omits wire format",
			data:     wavBytes,
			mimeType: "audio/wav",
			format:   &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1},
			wantMIME: "audio/wav",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := client.Prepare(t.Context(), llm.Input{
				Model: "gpt-6.3-astra",
				Messages: []llm.Message{
					llm.UserMessage(llm.Block(content.Block{
						Kind: content.KindAudio,
						Audio: &content.Audio{
							Source: content.Source{
								Data:     tc.data,
								MIMEType: tc.mimeType,
							},
							Format: tc.format,
						},
					})),
				},
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			part := firstInputAudioPart(t, req.Body())
			wantURL := "data:" + tc.wantMIME + ";base64," + base64.StdEncoding.EncodeToString(tc.data)
			if part["type"] != "input_audio" || part["audio_url"] != wantURL {
				t.Fatalf("audio part = %#v, want audio_url=%q", part, wantURL)
			}
			if _, hasFormat := part["format"]; hasFormat {
				t.Fatalf("container audio unexpectedly emitted format: %#v", part)
			}
		})
	}

	t.Run("inline audio in tool result", func(t *testing.T) {
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("Record a clip.")),
				llm.AssistantMessage(llm.Content{
					Kind: llm.ContentToolCall,
					ToolCall: &tool.Call{
						ID:   "call_2",
						Name: "record_audio",
						Args: json.RawMessage(`{}`),
					},
				}),
				{
					Role: llm.RoleUser,
					Content: []llm.Content{{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResult{
							CallID: "call_2",
							Output: tool.Output{
								Content: []content.Block{
									content.AudioBlock(content.Source{
										Data:     mp3Bytes,
										MIMEType: "audio/mpeg",
									}),
								},
							},
						},
					}},
				},
			},
		})
		if err != nil {
			t.Fatalf("Prepare inline tool result audio: %v", err)
		}
		part := firstToolOutputAudioPart(t, req.Body())
		wantURL := "data:audio/mpeg;base64," + base64.StdEncoding.EncodeToString(mp3Bytes)
		if part["type"] != "input_audio" || part["audio_url"] != wantURL {
			t.Fatalf("tool output audio part = %#v, want audio_url=%q", part, wantURL)
		}
	})
}

func TestPrepareAudioRawPCM(t *testing.T) {
	client, err := New(Config{
		APIKey:           "test-key",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	pcm := []byte{0x00, 0x01, 0x02, 0x03}

	for _, rate := range []int{8000, 16000, 24000, 48000} {
		t.Run("valid rate", func(t *testing.T) {
			req, err := client.Prepare(t.Context(), llm.Input{
				Model: "gpt-6.3-astra",
				Messages: []llm.Message{
					llm.UserMessage(llm.Block(content.Block{
						Kind: content.KindAudio,
						Audio: &content.Audio{
							Source: content.Source{
								Data:     pcm,
								MIMEType: "audio/pcm",
							},
							Format: &content.AudioFormat{
								Encoding:     "pcm_s16le",
								SampleRateHz: rate,
								Channels:     1,
							},
						},
					})),
				},
			})
			if err != nil {
				t.Fatalf("Prepare rate=%d: %v", rate, err)
			}
			part := firstInputAudioPart(t, req.Body())
			wantURL := "data:audio/pcm;base64," + base64.StdEncoding.EncodeToString(pcm)
			if part["type"] != "input_audio" || part["audio_url"] != wantURL {
				t.Fatalf("audio part = %#v", part)
			}
			format, ok := part["format"].(map[string]any)
			if !ok {
				t.Fatalf("missing format object: %#v", part)
			}
			if format["type"] != "audio/pcm" || format["sample_rate"] != float64(rate) {
				t.Fatalf("format = %#v, want type=audio/pcm sample_rate=%d", format, rate)
			}
		})
	}

	invalid := []struct {
		name     string
		format   *content.AudioFormat
		category llm.ErrorCategory
	}{
		{
			name:     "missing format",
			format:   nil,
			category: llm.ErrorUnsupported,
		},
		{
			name:     "empty encoding fails input validation",
			format:   &content.AudioFormat{Encoding: "", SampleRateHz: 16000, Channels: 1},
			category: llm.ErrorInvalidRequest,
		},
		{
			name:     "wrong encoding",
			format:   &content.AudioFormat{Encoding: "pcm_f32le", SampleRateHz: 16000, Channels: 1},
			category: llm.ErrorUnsupported,
		},
		{
			name:     "stereo channels",
			format:   &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 2},
			category: llm.ErrorUnsupported,
		},
		{
			name:     "sample rate below 8000",
			format:   &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 7999, Channels: 1},
			category: llm.ErrorUnsupported,
		},
		{
			name:     "sample rate above 48000",
			format:   &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 48001, Channels: 1},
			category: llm.ErrorUnsupported,
		},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Prepare(t.Context(), llm.Input{
				Model: "gpt-6.3-astra",
				Messages: []llm.Message{
					llm.UserMessage(llm.Block(content.Block{
						Kind: content.KindAudio,
						Audio: &content.Audio{
							Source: content.Source{
								Data:     pcm,
								MIMEType: "audio/pcm",
							},
							Format: tc.format,
						},
					})),
				},
			})
			assertErrorCategory(t, err, tc.category)
		})
	}
}

func TestPrepareAudioInlineSizeLimit(t *testing.T) {
	// Prefix "data:audio/wav;base64," is 22 bytes.
	// 50 MiB = 52,428,800 bytes -> max base64 bytes = 52,428,776 (multiple of 4),
	// which encodes at most 39,321,582 raw bytes.
	const maxWAVRawBytes = (maxInlineAudioDataURLBytes - len("data:audio/wav;base64,")) / 4 * 3

	wire := codec{origin: content.Origin{Provider: "openai", API: API, Model: "gpt-6.3-astra", Scope: "scope"}}

	t.Run("at 50 MiB limit", func(t *testing.T) {
		buf := make([]byte, maxWAVRawBytes)
		part, err := wire.encodeAudio(content.Audio{
			Source: content.Source{Data: buf, MIMEType: "audio/wav"},
		})
		if err != nil {
			t.Fatalf("audio at exact 50 MiB limit rejected: %v", err)
		}
		audioURL, _ := part["audio_url"].(string)
		if len(audioURL) > maxInlineAudioDataURLBytes {
			t.Fatalf("encoded data URL length %d exceeds 50 MiB", len(audioURL))
		}
	})

	t.Run("over 50 MiB limit", func(t *testing.T) {
		client, err := New(Config{APIKey: "test-key"})
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, maxWAVRawBytes+1)
		_, err = client.Prepare(t.Context(), llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
					Data:     buf,
					MIMEType: "audio/wav",
				}))),
			},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)
	})
}

func TestPrepareAudioRejections(t *testing.T) {
	client, err := New(Config{APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	origin := client.client.Origin("gpt-6.3-astra")

	cases := []struct {
		name    string
		message llm.Message
	}{
		{
			name: "assistant message audio",
			message: llm.AssistantMessage(llm.Block(content.AudioBlock(content.Source{
				Data:     []byte("ID3\x04\x00"),
				MIMEType: "audio/mpeg",
			}))),
		},
		{
			name: "remote HTTP URL",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				URL: "https://example.com/clip.mp3",
			}))),
		},
		{
			name: "provider-managed URI",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				URI:      "gs://bucket/clip.wav",
				MIMEType: "audio/wav",
				Origin:   origin,
			}))),
		},
		{
			name: "unsupported MIME audio/flac",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				Data:     []byte("fLaC\x00\x00"),
				MIMEType: "audio/flac",
			}))),
		},
		{
			name: "unsupported MIME video/quicktime",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				Data:     []byte{0, 1, 2, 3},
				MIMEType: "video/quicktime",
			}))),
		},
		{
			name: "malformed MIME",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				Data:     []byte{0, 1, 2, 3},
				MIMEType: "audio/wav; broken=",
			}))),
		},
		{
			name: "undetectable untyped bytes",
			message: llm.UserMessage(llm.Block(content.AudioBlock(content.Source{
				Data: []byte{0, 1, 2, 3},
			}))),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Prepare(t.Context(), llm.Input{
				Model:    "gpt-6.3-astra",
				Messages: []llm.Message{tc.message},
			})
			assertErrorCategory(t, err, llm.ErrorUnsupported)
		})
	}
}

func TestPrepareAudioCapabilitiesAndPromptCache(t *testing.T) {
	audioMsg := llm.UserMessage(
		llm.Block(content.AudioBlock(content.Source{
			Data:     []byte("ID3\x04\x00\x00\x00\x00\x00\x00"),
			MIMEType: "audio/mpeg",
		})),
		llm.Text("Summarize the audio."),
	)

	t.Run("gpt-6.3-astra strict supported with prompt cache", func(t *testing.T) {
		client, err := New(Config{
			APIKey:           "test-key",
			CapabilityPolicy: llm.CapabilityStrict,
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := client.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.3-astra",
			Messages: []llm.Message{audioMsg},
			Settings: llm.Settings{
				PromptCache: llm.PromptCache{
					Key: "audio-session-1",
					TTL: 2 * time.Hour,
				},
			},
		})
		if err != nil {
			t.Fatalf("Prepare strict gpt-6.3-astra: %v", err)
		}
		if len(req.Snapshot().Unverified) != 0 {
			t.Fatalf("unverified = %v, want empty", req.Snapshot().Unverified)
		}
		var body map[string]any
		if err := json.Unmarshal(req.Body(), &body); err != nil {
			t.Fatal(err)
		}
		if body["prompt_cache_key"] != "audio-session-1" {
			t.Fatalf("prompt_cache_key = %v", body["prompt_cache_key"])
		}
		opts, _ := body["prompt_cache_options"].(map[string]any)
		if opts["ttl"] != "12h" {
			t.Fatalf("prompt_cache_options = %#v", body["prompt_cache_options"])
		}
	})

	t.Run("other model unknown under strict and adjust", func(t *testing.T) {
		strict, err := New(Config{
			APIKey:           "test-key",
			CapabilityPolicy: llm.CapabilityStrict,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = strict.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.2-astra",
			Messages: []llm.Message{audioMsg},
		})
		assertErrorCategory(t, err, llm.ErrorUnsupported)

		adjust, err := New(Config{
			APIKey:           "test-key",
			CapabilityPolicy: llm.CapabilityAdjust,
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := adjust.Prepare(t.Context(), llm.Input{
			Model:    "gpt-6.2-astra",
			Messages: []llm.Message{audioMsg},
		})
		if err != nil {
			t.Fatalf("Prepare adjust gpt-6.2-astra: %v", err)
		}
		if !slices.Contains(req.Snapshot().Unverified, llm.FeatureAudio) {
			t.Fatalf("unverified = %v, want %s", req.Snapshot().Unverified, llm.FeatureAudio)
		}
	})

	t.Run("explicitly unsupported model rejected under both policies", func(t *testing.T) {
		info := llm.ModelInfo{
			Capabilities: llm.Capabilities{
				Features: map[llm.Feature]llm.Support{
					llm.FeatureText:  llm.SupportSupported,
					llm.FeatureAudio: llm.SupportUnsupported,
				},
			},
			Evidence: llm.ModelEvidence{
				Model:       "no-audio",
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
				Models:           map[string]llm.ModelInfo{"no-audio": info},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Prepare(t.Context(), llm.Input{
				Model:    "no-audio",
				Messages: []llm.Message{audioMsg},
			})
			assertErrorCategory(t, err, llm.ErrorUnsupported)
		}
	})
}

func firstInputAudioPart(t *testing.T, raw []byte) map[string]any {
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
			if part["type"] == "input_audio" {
				return part
			}
		}
	}
	t.Fatalf("no input_audio part found in %s", raw)
	return nil
}

func firstToolOutputAudioPart(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body struct {
		Input []struct {
			Type   string           `json:"type"`
			Output []map[string]any `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	for _, item := range body.Input {
		if item.Type != "function_call_output" {
			continue
		}
		for _, part := range item.Output {
			if part["type"] == "input_audio" {
				return part
			}
		}
	}
	t.Fatalf("no input_audio tool output part found in %s", raw)
	return nil
}

func assertErrorCategory(t *testing.T, err error, want llm.ErrorCategory) {
	t.Helper()
	e, ok := errors.AsType[*llm.Error](err)
	if !ok || e.Category != want {
		t.Fatalf("err = %v, want *llm.Error with category %q", err, want)
	}
}
