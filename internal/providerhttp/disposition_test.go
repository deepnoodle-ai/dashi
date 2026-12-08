package providerhttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
)

func TestPostReportsOnlyProvenNoEffect(t *testing.T) {
	for _, tc := range []struct {
		status     int
		sendStatus llm.SendStatus
	}{
		{
			400,
			llm.SendStatusProviderRejected,
		},
		{
			429,
			llm.SendStatusProviderRejected,
		},
		{
			408,
			llm.SendStatusUnknown,
		},
		{
			409,
			llm.SendStatusUnknown,
		},
		{
			503,
			llm.SendStatusUnknown,
		},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer server.Close()
			client, err := NewClient(
				"test",
				"test.chat",
				server.URL,
				"",
				nil,
				nil,
				nil,
				llm.CapabilityAdjust,
				llm.HTTPTimeouts{},
				llm.HTTPRetries{},
			)
			if err != nil {
				t.Fatal(err)
			}
			request, err := client.Prepare(
				llm.Input{
					Model: "m",
					Messages: []llm.Message{
						llm.UserMessage(llm.Text("hello")),
					},
				},
				llm.Input{
					Model: "m",
					Messages: []llm.Message{
						llm.UserMessage(llm.Text("hello")),
					},
				},
				map[string]any{
					"model": "m",
				},
				nil,
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Post(
				t.Context(),
				request,
			)
			failure, ok := errors.AsType[*llm.Error](err)
			if !ok || failure.SendStatus != tc.sendStatus {
				t.Fatalf(
					"failure=%+v err=%v",
					failure,
					err,
				)
			}
		})
	}
}

func TestCanceledPostIsKnownNotDispatched(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("request dispatched") }))
	defer server.Close()
	client, err := NewClient(
		"test",
		"test.chat",
		server.URL,
		"",
		nil,
		nil,
		nil,
		llm.CapabilityAdjust,
		llm.HTTPTimeouts{},
		llm.HTTPRetries{},
	)
	if err != nil {
		t.Fatal(err)
	}
	input := llm.Input{
		Model: "m",
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("hello")),
		},
	}
	request, err := client.Prepare(
		input,
		input,
		map[string]any{
			"model": "m",
		},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.Post(ctx, request)
	failure, ok := errors.AsType[*llm.Error](err)
	if !errors.Is(
		err,
		context.Canceled,
	) || !ok || failure.SendStatus != llm.SendStatusNotSent {
		t.Fatalf("failure=%+v err=%v", failure, err)
	}
}
