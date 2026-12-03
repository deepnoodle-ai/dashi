package providers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestPrepareControlsMatchDispatchedBytes(t *testing.T) {
	zero, parallel := 0.0, false
	for _, tc := range cases(t) {
		for _, mode := range []struct {
			name   string
			stream bool
		}{{name: "complete"}, {name: "stream", stream: true}} {
			for _, setting := range []struct {
				name     string
				settings llm.Settings
			}{
				{name: "defaults"},
				{
					name: "explicit zero and false",
					settings: llm.Settings{
						MaxTokens:     2048,
						Temperature:   &zero,
						ParallelTools: &parallel,
					},
				},
				{
					name: "native budget",
					settings: llm.Settings{
						Reasoning: &llm.ReasoningSettings{BudgetTokens: 2048},
					},
				},
				{
					name:     "native effort",
					settings: llm.Settings{Reasoning: &llm.ReasoningSettings{Effort: "low"}},
				},
				{
					name: "forced tool",
					settings: llm.Settings{
						ToolChoice:    &llm.ToolChoice{Mode: llm.ToolChoiceTool, Name: "act"},
						ParallelTools: &parallel,
					},
				},
			} {
				if tc.name == "openai" && setting.name == "native budget" {
					continue
				}
				t.Run(tc.name+"/"+mode.name+"/"+setting.name, func(t *testing.T) {
					var sent []byte
					server := serve(
						t,
						func(w http.ResponseWriter, r *http.Request) {
							sent, _ = io.ReadAll(r.Body)
							if mode.stream {
								io.WriteString(w, tc.stream)
							} else {
								io.WriteString(w, tc.complete)
							}
						},
					)
					info := controlsModel(tc, server.URL)
					catalog := map[string]llm.ModelInfo{"requested": info}
					var p llm.Client
					if tc.name == "anthropic" {
						p = newMessages(
							t,
							messages.Config{
								Provider: tc.name,
								APIKey:   "test",
								Endpoint: server.URL,
								Models:   catalog,
							},
						)
					} else {
						p = configured(
							t,
							tc,
							clientConfig{
								endpoint: server.URL,
								models:   catalog,
							},
						)
					}
					r := modelInput()
					r.Stream, r.Settings = mode.stream, setting.settings
					r.Tools = []tool.Definition{
						{Name: "act", Schema: json.RawMessage(`{"type":"object"}`)},
					}
					original := mustJSON(r)
					prep, err := p.Prepare(t.Context(), r)
					if err != nil {
						t.Fatalf("prepare supported controls: %v", err)
					}
					if sent != nil ||
						mustJSON(prep.Input()) != original ||
						mustJSON(r) != original {
						t.Fatal("preparation dispatched or changed requested controls")
					}
					want := map[string]any{"stream": mode.stream}
					// The unset limit defaults to the model's 8192 limit,
					// which is below llm.DefaultMaxTokens.
					limit := r.Settings.MaxTokens
					if limit == 0 {
						limit = 8192
					}
					if prep.Effective().MaxTokens != limit {
						t.Fatal("effective limit differs from the default or explicit setting")
					}
					if tc.name == "anthropic" {
						want["max_tokens"] = float64(limit)
						if r.Settings.Reasoning != nil {
							binding := map[string]any{"prefix_mismatch_behavior": "drop_block"}
							if r.Settings.Reasoning.BudgetTokens > 0 {
								want["thinking"] = map[string]any{
									"type":          "enabled",
									"budget_tokens": float64(2048),
									"block_binding": binding,
								}
							} else {
								want["thinking"] = map[string]any{"type": "adaptive", "block_binding": binding}
								want["output_config"] = map[string]any{"effort": "low"}
							}
						}
						if r.Settings.ParallelTools != nil {
							choice := map[string]any{
								"type":                      "auto",
								"disable_parallel_tool_use": true,
							}
							if r.Settings.ToolChoice != nil {
								choice["type"], choice["name"] = "tool", "act"
							} else if prep.Effective().ToolChoice == nil ||
								prep.Effective().ToolChoice.Mode != llm.ToolChoiceAuto {
								t.Fatal("implicit tool choice missing from effective settings")
							}
							want["tool_choice"] = choice
						}
					} else {
						want["store"] = false
						want["include"] = []any{"reasoning.encrypted_content"}
						want["max_output_tokens"] = float64(limit)
						if r.Settings.Reasoning != nil {
							want["reasoning"] = map[string]any{"effort": "low"}
						}
						if r.Settings.ParallelTools != nil {
							want["parallel_tool_calls"] = false
						}
						if r.Settings.ToolChoice != nil {
							want["tool_choice"] = map[string]any{"type": "function", "name": "act"}
						}
						effective := prep.Effective()
						effective.MaxTokens = r.Settings.MaxTokens
						if len(prep.Warnings()) != 0 || !reflect.DeepEqual(
							effective,
							r.Settings,
						) {
							t.Fatal("Responses adjusted supported settings")
						}
					}
					if r.Settings.Temperature != nil {
						want["temperature"] = 0.0
					}
					var body map[string]any
					if err := json.Unmarshal(prep.Body(), &body); err != nil {
						t.Fatal(err)
					}
					for _, key := range []string{"model", "tools", "messages", "input"} {
						delete(body, key)
					}
					if !reflect.DeepEqual(body, want) {
						t.Fatalf(
							"encoded controls = %s, want %s",
							mustJSON(body),
							mustJSON(want),
						)
					}
					if _, err := p.Send(
						t.Context(),
						llm.Call{
							Request: prep,
						},
					); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(sent, prep.Body()) {
						t.Fatal("dispatch changed prepared bytes")
					}
					if prep.Snapshot().ModelInfo.Evidence.Method != llm.EvidenceFixture {
						t.Fatal("local success was promoted to live qualification")
					}
				})
			}
		}
	}
}

func TestPrepareRejectsControlCombinationsOffline(t *testing.T) {
	temperature := 0.5
	for _, tc := range cases(t) {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := serve(
				t,
				func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
				},
			)
			// adjusts names cases that Messages can fit to a nearby valid
			// request; every other case has no safe substitute.
			for _, test := range []struct {
				name     string
				settings llm.Settings
				prefill  bool
				adjusts  bool
			}{
				{
					name: "effort and budget",
					settings: llm.Settings{
						Reasoning: &llm.ReasoningSettings{Effort: "low", BudgetTokens: 1024},
					},
				},
				{
					name: "unknown effort",
					settings: llm.Settings{
						Reasoning: &llm.ReasoningSettings{Effort: "invented"},
					},
				},
				{
					name:    "budget below minimum",
					adjusts: true,
					settings: llm.Settings{
						MaxTokens: 4096,
						Reasoning: &llm.ReasoningSettings{BudgetTokens: 1023},
					},
				},
				{
					name:    "budget equals explicit limit",
					adjusts: true,
					settings: llm.Settings{
						MaxTokens: 2048,
						Reasoning: &llm.ReasoningSettings{BudgetTokens: 2048},
					},
				},
				{
					name:    "budget and temperature",
					adjusts: true,
					settings: llm.Settings{
						MaxTokens:   4096,
						Temperature: &temperature,
						Reasoning:   &llm.ReasoningSettings{BudgetTokens: 1024},
					},
				},
				{
					name: "budget and forced tool",
					settings: llm.Settings{
						MaxTokens:  4096,
						ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny},
						Reasoning:  &llm.ReasoningSettings{BudgetTokens: 1024},
					},
				},
				{
					name:    "budget and prefill",
					prefill: true,
					settings: llm.Settings{
						MaxTokens: 4096,
						Reasoning: &llm.ReasoningSettings{BudgetTokens: 1024},
					},
				},
			} {
				for _, policy := range []llm.CapabilityPolicy{
					llm.CapabilityAdjust,
					llm.CapabilityStrict,
				} {
					t.Run(
						test.name+"/"+string(policy),
						func(t *testing.T) {
							p := configured(
								t,
								tc,
								clientConfig{
									endpoint: server.URL,
									policy:   policy,
								},
							)
							r := modelInput()
							r.Settings = test.settings
							r.Tools = []tool.Definition{
								{Name: "act", Schema: json.RawMessage(`{}`)},
							}
							if test.prefill {
								r.Messages = append(
									r.Messages,
									llm.AssistantMessage(llm.Text("prefix")),
									llm.Message{
										Role:    llm.RoleSystem,
										Content: []llm.Content{llm.Text("system text")},
									},
								)
							}
							prep, err := p.Prepare(t.Context(), r)
							if test.adjusts &&
								tc.name == "anthropic" &&
								policy == llm.CapabilityAdjust {
								if err != nil {
									t.Fatalf("fittable combination was rejected: %v", err)
								}
								if len(prep.Warnings()) == 0 {
									t.Fatal("fitted combination carried no warning")
								}
								return
							}
							failure, ok := errors.AsType[*llm.Error](err)
							if !ok ||
								(failure.Category != llm.ErrorUnsupported &&
									failure.Category != llm.ErrorInvalidRequest) ||
								len(prep.Body()) != 0 {
								t.Fatalf("invalid combination produced a callable request: %v", err)
							}
						},
					)
				}
			}
			if calls.Load() != 0 {
				t.Fatal("rejected preparation contacted provider")
			}
		})
	}
}

func TestPrepareFitsBudgetBelowDefaultMaxTokens(t *testing.T) {
	for _, test := range []struct {
		name      string
		modelMax  int
		budget    int
		maxTokens int
		sent      int
	}{
		{
			name:      "default leaves room",
			budget:    2048,
			maxTokens: llm.DefaultMaxTokens,
			sent:      2048,
		},
		{
			name:      "budget above default",
			budget:    40_000,
			maxTokens: llm.DefaultMaxTokens,
			sent:      llm.DefaultMaxTokens - 1,
		},
		{
			name:      "small model limit",
			modelMax:  1500,
			budget:    2048,
			maxTokens: 1500,
			sent:      1499,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			const endpoint = "https://api.anthropic.com/v1/messages"
			tc := providerCase{name: "anthropic"}
			info := textModel(tc, endpoint)
			info.Capabilities.MaxOutputTokens = test.modelMax
			p := newMessages(
				t,
				messages.Config{
					APIKey: "test",
					Models: map[string]llm.ModelInfo{"requested": info},
				},
			)
			r := modelInput()
			r.Settings.Reasoning = &llm.ReasoningSettings{
				BudgetTokens: test.budget,
			}
			prep, err := p.Prepare(t.Context(), r)
			if err != nil {
				t.Fatalf("budget did not fit below the default limit: %v", err)
			}
			if got := prep.Effective().MaxTokens; got != test.maxTokens {
				t.Fatalf("max tokens = %d, want %d", got, test.maxTokens)
			}
			if got := prep.Effective().Reasoning.BudgetTokens; got != test.sent {
				t.Fatalf("budget = %d, want %d", got, test.sent)
			}
			clamped := test.sent != test.budget
			if clamped != (len(prep.Warnings()) == 1) {
				t.Fatalf("budget warnings = %+v", prep.Warnings())
			}
		})
	}
}

func TestModelEvidenceMustMatchConfiguredDestination(t *testing.T) {
	for _, tc := range cases(t) {
		for _, test := range []struct {
			name string
			edit func(*llm.ModelEvidence)
		}{
			{
				name: "other API",
				edit: func(e *llm.ModelEvidence) {
					e.API = "other.api"
				},
			},
			{
				name: "other host",
				edit: func(e *llm.ModelEvidence) {
					e.Endpoint = "https://other.example/api"
				},
			},
			{
				name: "other path",
				edit: func(e *llm.ModelEvidence) {
					e.Endpoint += "/other"
				},
			},
			{
				name: "other API version",
				edit: func(e *llm.ModelEvidence) {
					e.Endpoint += "?api-version=other"
				},
			},
			{
				name: "other model",
				edit: func(e *llm.ModelEvidence) {
					e.Model = "other"
				},
			},
		} {
			t.Run(tc.name+"/"+test.name, func(t *testing.T) {
				endpoint := "https://example.com/api"
				info := textModel(tc, endpoint)
				test.edit(&info.Evidence)
				catalog := map[string]llm.ModelInfo{"requested": info}
				var err error
				if tc.name == "anthropic" {
					_, err = messages.New(messages.Config{
						Provider:         "test",
						APIKey:           "test",
						Endpoint:         endpoint,
						Models:           catalog,
						CapabilityPolicy: llm.CapabilityAdjust,
					})
				} else {
					_, err = responses.New(responses.Config{
						Provider:         "test",
						APIKey:           "test",
						Endpoint:         endpoint,
						Models:           catalog,
						CapabilityPolicy: llm.CapabilityAdjust,
					})
				}
				if err == nil {
					t.Fatal("provider silently rebound evidence to a different destination")
				}
			})
		}
	}
}

func TestPrepareRecordsUnknownOutputControl(t *testing.T) {
	for _, tc := range cases(t) {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := "https://example.com/api"
			info := textModel(tc, endpoint)
			delete(info.Capabilities.Features, llm.FeatureMaxTokens)
			catalog := map[string]llm.ModelInfo{"requested": info}
			r := modelInput()
			r.Settings.MaxTokens = 2048
			strict := configured(
				t,
				tc,
				clientConfig{
					endpoint: endpoint,
					models:   catalog,
					policy:   llm.CapabilityStrict,
				},
			)
			if _, err := strict.Prepare(t.Context(), r); err == nil {
				t.Fatal("unknown output control passed strict preparation")
			}
			allow := configured(
				t,
				tc,
				clientConfig{
					endpoint: endpoint,
					models:   catalog,
				},
			)
			prep, err := allow.Prepare(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			if prep.Snapshot().CapabilityPolicy != llm.CapabilityAdjust ||
				!slices.Equal(
					prep.Snapshot().Unverified,
					[]llm.Feature{
						llm.FeatureMaxTokens,
					},
				) {
				t.Fatal("output control uncertainty or explicit policy was lost")
			}
		})
	}
}

func TestRequestRemainsPerAttemptAfterDispatchFailure(t *testing.T) {
	for _, tc := range cases(t) {
		t.Run(tc.name, func(t *testing.T) {
			var bodies [][]byte
			server := serve(
				t,
				func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					bodies = append(bodies, body)
					if len(bodies) == 1 {
						http.Error(w, "overloaded", http.StatusServiceUnavailable)
						return
					}
					io.WriteString(w, tc.complete)
				},
			)
			firstInfo := textModel(tc, server.URL)
			secondInfo := firstInfo.Clone()
			secondInfo.Evidence.Model = "fallback"
			p := configured(
				t,
				tc,
				clientConfig{
					endpoint: server.URL,
					models: map[string]llm.ModelInfo{
						"requested": firstInfo,
						"fallback":  secondInfo,
					},
				},
			)
			firstRequest, secondRequest := modelInput(), modelInput()
			firstRequest.Settings.MaxTokens = 2048
			secondRequest.Model, secondRequest.Settings.MaxTokens = "fallback", 4096
			first, err := p.Prepare(t.Context(), firstRequest)
			if err != nil {
				t.Fatal(err)
			}
			second, err := p.Prepare(t.Context(), secondRequest)
			if err != nil {
				t.Fatal(err)
			}
			firstRecord, secondRecord := mustJSON(first.Snapshot()), mustJSON(second.Snapshot())
			if len(bodies) != 0 {
				t.Fatal("preparation dispatched an attempt")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := p.Send(
				ctx,
				llm.Call{
					Request: first,
				},
			); !errors.Is(err, context.Canceled) || len(bodies) != 0 {
				t.Fatal("preparation or Send invocation was mistaken for dispatch", err)
			}
			if _, err := p.Send(
				t.Context(),
				llm.Call{
					Request: first,
				},
			); err == nil {
				t.Fatal("failed dispatch lost its error")
			}
			result, err := p.Send(t.Context(), llm.Call{Request: second})
			if err != nil {
				t.Fatal(err)
			}
			if len(bodies) != 2 || !bytes.Equal(
				bodies[0],
				first.Body(),
			) || !bytes.Equal(
				bodies[1],
				second.Body(),
			) {
				t.Fatal("attempt bodies were retried or mixed")
			}
			if mustJSON(first.Snapshot()) != firstRecord ||
				mustJSON(second.Snapshot()) != secondRecord ||
				first.Effective().MaxTokens != 2048 ||
				second.Effective().MaxTokens != 4096 ||
				result.Requested.Model != "fallback" ||
				second.Snapshot().ModelInfo.Evidence.Model != "fallback" {
				t.Fatal("dispatch or fallback changed per-attempt facts")
			}
		})
	}
}

func TestPrepareFitsDefaultToModelLimit(t *testing.T) {
	for _, tc := range cases(t) {
		endpoint := "https://api.openai.com/v1/responses"
		if tc.name == "anthropic" {
			endpoint = "https://api.anthropic.com/v1/messages"
		}
		info := textModel(tc, endpoint)
		info.Capabilities.MaxOutputTokens = 2048
		models := map[string]llm.ModelInfo{"requested": info}
		for _, policy := range []llm.CapabilityPolicy{
			llm.CapabilityAdjust,
			llm.CapabilityStrict,
		} {
			t.Run(tc.name+"/"+string(policy), func(t *testing.T) {
				p := configured(
					t,
					tc,
					clientConfig{
						endpoint: endpoint,
						models:   models,
						policy:   policy,
					},
				)
				prep, err := p.Prepare(t.Context(), modelInput())
				if err != nil {
					t.Fatal(err)
				}
				if got := prep.Effective().MaxTokens; got != 2048 {
					t.Fatalf("default max tokens = %d, want 2048", got)
				}
				// The public Messages endpoint also records its default cache
				// lifetime; only the output limit matters here.
				adjustments := slices.DeleteFunc(
					prep.Adjustments(),
					func(a llm.Adjustment) bool {
						return a.Field == llm.SettingPromptCacheTTL
					},
				)
				if len(adjustments) != 1 ||
					adjustments[0].Action != llm.AdjustmentDefault {
					t.Fatalf("fitted default recorded as %+v", adjustments)
				}
				if len(prep.Warnings()) != 0 {
					t.Fatal("a default the caller never set produced a warning")
				}
			})
		}
	}
}

func controlsModel(tc providerCase, endpoint string) llm.ModelInfo {
	info := textModel(tc, endpoint)
	for _, f := range []llm.Feature{
		llm.FeatureStreaming,
		llm.FeatureTools,
		llm.FeatureTemperature,
		llm.FeatureReasoningEffort,
		llm.FeatureReasoningBudget,
		llm.FeatureToolChoice,
		llm.FeatureParallelTools,
	} {
		info.Capabilities.Features[f] = llm.SupportSupported
	}
	info.Capabilities.MaxOutputTokens = 8192
	info.Capabilities.ReasoningEfforts = []string{"low"}
	return info
}
