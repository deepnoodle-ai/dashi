package responses

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"strings"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

const (
	// clientVideoAPI tags content.Origin on caller-hosted client video
	// references so they stay distinct from OpenAI Files API uploads and
	// are rejected by other providers and APIs.
	clientVideoAPI = "openai.responses.client_video"

	// VideoMetadataToolName is the tool.Call.Name emitted when OpenAI
	// returns a client-executed video_metadata_call item.
	VideoMetadataToolName = "video_metadata"

	// VideoReadToolName is the tool.Call.Name emitted when OpenAI returns
	// a client-executed video_read_call item.
	VideoReadToolName = "video_read"

	// maxVideoFrameBytes is OpenAI's 50 MiB limit on each client video
	// frame before base64 encoding.
	maxVideoFrameBytes = 50 << 20

	// maxRequestInlineMediaBytes is OpenAI's 512 MiB request-wide ceiling
	// across all inline image and audio data URLs, including URL prefixes
	// and replayed items (the total must be strictly less than 512 MiB).
	maxRequestInlineMediaBytes = 512 << 20
)

// ClientVideoOrigin identifies a caller-hosted video ID for OpenAI's
// client-executed video_read tool. Unlike Client.FileOrigin, a client video ID
// is chosen by the application and does not depend on OpenAI credentials.
func ClientVideoOrigin() content.Origin {
	return content.Origin{
		Provider: "openai",
		API:      clientVideoAPI,
		Scope:    "client",
	}
}

// ClientVideoBlock builds a content.KindVideo block referencing a caller-hosted
// video ID for OpenAI's client-executed video_read tool. Pass it alongside a
// video_read tool created with VideoReadToolOptions{Execution: "client"}.
func ClientVideoBlock(videoID string) content.Block {
	return content.VideoBlock(content.Source{
		ID:     videoID,
		Origin: ClientVideoOrigin(),
	})
}

// VideoMetadataCall holds the parsed arguments of a client-executed
// video_metadata_call tool call.
type VideoMetadataCall struct {
	VideoID string `json:"video_id"`
}

// VideoReadCall holds the parsed arguments of a client-executed
// video_read_call tool call.
type VideoReadCall struct {
	VideoID      string           `json:"video_id"`
	StartSeconds float64          `json:"start_seconds"`
	EndSeconds   float64          `json:"end_seconds"`
	Modalities   []string         `json:"modalities,omitempty"`
	Frames       *VideoReadFrames `json:"frames,omitempty"`
	Compression  *float64         `json:"compression,omitempty"`
}

// VideoReadFrames describes the frame sampling requested by a video_read_call.
type VideoReadFrames struct {
	FPS  float64         `json:"fps,omitempty"`
	Size *VideoReadSize  `json:"size,omitempty"`
	Crop json.RawMessage `json:"crop,omitempty"`
}

// VideoReadSize gives the target pixel dimensions for sampled video frames.
type VideoReadSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ParseVideoMetadataCall decodes a client-executed video_metadata tool call.
func ParseVideoMetadataCall(call tool.Call) (VideoMetadataCall, error) {
	if call.Name != VideoMetadataToolName {
		return VideoMetadataCall{}, fmt.Errorf(
			"responses: expected %q tool call, got %q",
			VideoMetadataToolName,
			call.Name,
		)
	}
	var parsed VideoMetadataCall
	if err := json.Unmarshal(call.Args, &parsed); err != nil {
		return VideoMetadataCall{}, fmt.Errorf("responses: parse video metadata call: %w", err)
	}
	if parsed.VideoID == "" {
		return VideoMetadataCall{}, errors.New("responses: video metadata call requires video_id")
	}
	return parsed, nil
}

// ParseVideoReadCall decodes a client-executed video_read tool call.
func ParseVideoReadCall(call tool.Call) (VideoReadCall, error) {
	if call.Name != VideoReadToolName {
		return VideoReadCall{}, fmt.Errorf(
			"responses: expected %q tool call, got %q",
			VideoReadToolName,
			call.Name,
		)
	}
	var parsed VideoReadCall
	if err := json.Unmarshal(call.Args, &parsed); err != nil {
		return VideoReadCall{}, fmt.Errorf("responses: parse video read call: %w", err)
	}
	if parsed.VideoID == "" {
		return VideoReadCall{}, errors.New("responses: video read call requires video_id")
	}
	return parsed, nil
}

// VideoMetadataOutput is the application's reply to a client-executed
// video_metadata_call. Set either Error (a brief diagnostic message when
// metadata is unavailable) or all metadata properties of the source recording.
type VideoMetadataOutput struct {
	DurationSeconds float64 `json:"duration_seconds"`
	Width           int     `json:"width"`
	Height          int     `json:"height"`
	SourceFPS       float64 `json:"source_fps"`
	HasAudio        bool    `json:"has_audio"`
	Error           string  `json:"error,omitempty"`
}

// Validate checks that o describes valid video metadata or a diagnostic error.
func (o VideoMetadataOutput) Validate() error {
	if o.Error != "" {
		if strings.TrimSpace(o.Error) == "" {
			return errors.New("responses: video metadata output error must not be blank")
		}
		if o.DurationSeconds != 0 || o.Width != 0 || o.Height != 0 || o.SourceFPS != 0 || o.HasAudio {
			return errors.New("responses: video metadata output cannot set both metadata and error")
		}
		return nil
	}
	if !isPositiveFinite(o.DurationSeconds) {
		return errors.New("responses: video metadata duration_seconds must be positive")
	}
	if o.Width <= 0 || o.Height <= 0 {
		return errors.New("responses: video metadata width and height must be positive")
	}
	if !isPositiveFinite(o.SourceFPS) {
		return errors.New("responses: video metadata source_fps must be positive")
	}
	return nil
}

// ToolOutput validates o and encodes it as a tool.Output for llm.ToolResult.
func (o VideoMetadataOutput) ToolOutput() (tool.Output, error) {
	if err := o.Validate(); err != nil {
		return tool.Output{}, err
	}
	if o.Error != "" {
		if !strings.HasPrefix(strings.TrimSpace(o.Error), "{") {
			return tool.TextOutput(o.Error), nil
		}
		raw, err := json.Marshal(struct {
			Error string `json:"error"`
		}{Error: o.Error})
		if err != nil {
			return tool.Output{}, err
		}
		return tool.TextOutput(string(raw)), nil
	}
	wire := struct {
		DurationSeconds float64 `json:"duration_seconds"`
		Width           int     `json:"width"`
		Height          int     `json:"height"`
		SourceFPS       float64 `json:"source_fps"`
		HasAudio        bool    `json:"has_audio"`
	}{
		DurationSeconds: o.DurationSeconds,
		Width:           o.Width,
		Height:          o.Height,
		SourceFPS:       o.SourceFPS,
		HasAudio:        o.HasAudio,
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return tool.Output{}, err
	}
	return tool.TextOutput(string(raw)), nil
}

// VideoReadOutput is the application's reply to a client-executed
// video_read_call. Set either Error (a brief diagnostic message when the read
// cannot be fulfilled) or at least one of Frames and Audio.
type VideoReadOutput struct {
	Frames []VideoReadFrame `json:"frames,omitempty"`
	Audio  *VideoReadAudio  `json:"audio,omitempty"`
	Error  string           `json:"error,omitempty"`
}

// VideoReadFrame is one sampled frame returned to a client video_read_call.
// Supply either ImageURL (a data:image/jpeg or data:image/png base64 data URL)
// or Data (raw JPEG or PNG bytes up to 50 MiB before encoding, with optional
// MIMEType). Frames must be ordered by strictly increasing TimestampSeconds.
type VideoReadFrame struct {
	TimestampSeconds float64 `json:"timestamp_seconds"`
	ImageURL         string  `json:"image_url,omitempty"`
	Data             []byte  `json:"-"`
	MIMEType         string  `json:"-"`
}

// VideoReadAudio is the soundtrack clip returned to a client video_read_call.
// Supply either AudioURL (a data:audio/wav or data:audio/mp4 base64 data URL up
// to 50 MiB) or Data (raw WAV or M4A bytes, with optional MIMEType). Clips must
// be at least 12.5 ms long; omit Audio for silent recordings.
type VideoReadAudio struct {
	StartSeconds float64 `json:"start_seconds"`
	AudioURL     string  `json:"audio_url,omitempty"`
	Data         []byte  `json:"-"`
	MIMEType     string  `json:"-"`
}

type videoReadWireOutput struct {
	Frames []videoReadWireFrame `json:"frames,omitempty"`
	Audio  *videoReadWireAudio  `json:"audio,omitempty"`
}

type videoReadWireFrame struct {
	TimestampSeconds float64 `json:"timestamp_seconds"`
	ImageURL         string  `json:"image_url"`
}

type videoReadWireAudio struct {
	StartSeconds float64 `json:"start_seconds"`
	AudioURL     string  `json:"audio_url"`
}

// Validate checks that o describes valid video frames/audio or a diagnostic
// error, including MIME types, strictly increasing frame timestamps, and
// OpenAI's 50 MiB per-frame / per-audio-URL and 512 MiB total limits.
func (o VideoReadOutput) Validate() error {
	_, _, err := o.normalize()
	return err
}

// ToolOutput validates o, encodes any raw frame or audio bytes as base64 data
// URLs, and returns a tool.Output for llm.ToolResult.
func (o VideoReadOutput) ToolOutput() (tool.Output, error) {
	wire, diag, err := o.normalize()
	if err != nil {
		return tool.Output{}, err
	}
	if diag != "" {
		if !strings.HasPrefix(strings.TrimSpace(diag), "{") {
			return tool.TextOutput(diag), nil
		}
		raw, err := json.Marshal(struct {
			Error string `json:"error"`
		}{Error: diag})
		if err != nil {
			return tool.Output{}, err
		}
		return tool.TextOutput(string(raw)), nil
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		return tool.Output{}, err
	}
	return tool.TextOutput(string(raw)), nil
}

func (o VideoReadOutput) normalize() (videoReadWireOutput, string, error) {
	if o.Error != "" {
		if strings.TrimSpace(o.Error) == "" {
			return videoReadWireOutput{}, "", errors.New(
				"responses: video read output error must not be blank",
			)
		}
		if len(o.Frames) > 0 || o.Audio != nil {
			return videoReadWireOutput{}, "", errors.New(
				"responses: video read output cannot set both media and error",
			)
		}
		return videoReadWireOutput{}, o.Error, nil
	}
	if len(o.Frames) == 0 && o.Audio == nil {
		return videoReadWireOutput{}, "", errors.New(
			"responses: video read output requires frames, audio, or an error",
		)
	}
	var wire videoReadWireOutput
	var totalBytes int64
	if len(o.Frames) > 0 {
		wire.Frames = make([]videoReadWireFrame, 0, len(o.Frames))
		var prevTimestamp float64
		for i, frame := range o.Frames {
			if !isNonNegativeFinite(frame.TimestampSeconds) {
				return videoReadWireOutput{}, "", fmt.Errorf(
					"responses: video read frame %d timestamp_seconds must be finite and nonnegative",
					i,
				)
			}
			if i > 0 && frame.TimestampSeconds <= prevTimestamp {
				return videoReadWireOutput{}, "", fmt.Errorf(
					"responses: video read frames must have strictly increasing timestamps (frame %d: %g <= %g)",
					i,
					frame.TimestampSeconds,
					prevTimestamp,
				)
			}
			prevTimestamp = frame.TimestampSeconds
			imageURL, err := normalizeVideoFrameURL(frame)
			if err != nil {
				return videoReadWireOutput{}, "", fmt.Errorf("responses: video read frame %d: %w", i, err)
			}
			totalBytes += int64(len(imageURL))
			wire.Frames = append(wire.Frames, videoReadWireFrame{
				TimestampSeconds: frame.TimestampSeconds,
				ImageURL:         imageURL,
			})
		}
	}
	if o.Audio != nil {
		if !isNonNegativeFinite(o.Audio.StartSeconds) {
			return videoReadWireOutput{}, "", errors.New(
				"responses: video read audio start_seconds must be finite and nonnegative",
			)
		}
		audioURL, err := normalizeVideoAudioURL(*o.Audio)
		if err != nil {
			return videoReadWireOutput{}, "", fmt.Errorf("responses: video read audio: %w", err)
		}
		totalBytes += int64(len(audioURL))
		wire.Audio = &videoReadWireAudio{
			StartSeconds: o.Audio.StartSeconds,
			AudioURL:     audioURL,
		}
	}
	if totalBytes >= maxRequestInlineMediaBytes {
		return videoReadWireOutput{}, "", fmt.Errorf(
			"responses: video read inline data URLs total %d bytes, reaching the 512 MiB limit",
			totalBytes,
		)
	}
	return wire, "", nil
}

func normalizeVideoFrameURL(frame VideoReadFrame) (string, error) {
	hasURL := frame.ImageURL != ""
	hasData := frame.Data != nil
	if hasURL == hasData {
		return "", errors.New("requires exactly one of ImageURL or Data")
	}
	if hasData {
		if len(frame.Data) == 0 {
			return "", errors.New("frame data is empty")
		}
		if int64(len(frame.Data)) > maxVideoFrameBytes {
			return "", fmt.Errorf(
				"image is %d bytes before encoding, exceeding the 50 MiB limit",
				len(frame.Data),
			)
		}
		rawMIME := frame.MIMEType
		if rawMIME == "" {
			rawMIME = content.DetectMIMEType(frame.Data, "")
		}
		mimeType := normalizeVideoFrameMIME(rawMIME)
		if mimeType == "" {
			return "", fmt.Errorf("unsupported frame MIME type %q; use image/jpeg or image/png", rawMIME)
		}
		return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(frame.Data), nil
	}
	mediaType, payload, err := parseBase64DataURL(frame.ImageURL)
	if err != nil {
		return "", err
	}
	mimeType := normalizeVideoFrameMIME(mediaType)
	if mimeType == "" {
		return "", fmt.Errorf("unsupported frame MIME type %q; use image/jpeg or image/png", mediaType)
	}
	decodedLen, err := validateBase64Payload(payload, maxVideoFrameBytes)
	if err != nil {
		return "", err
	}
	if decodedLen == 0 {
		return "", errors.New("frame data URL is empty")
	}
	if mediaType == mimeType {
		return frame.ImageURL, nil
	}
	return "data:" + mimeType + ";base64," + payload, nil
}

func normalizeVideoAudioURL(audio VideoReadAudio) (string, error) {
	hasURL := audio.AudioURL != ""
	hasData := audio.Data != nil
	if hasURL == hasData {
		return "", errors.New("requires exactly one of AudioURL or Data")
	}
	if hasData {
		if len(audio.Data) == 0 {
			return "", errors.New("audio data is empty")
		}
		rawMIME := audio.MIMEType
		if rawMIME == "" {
			rawMIME = content.DetectMIMEType(audio.Data, "")
		}
		mimeType := normalizeVideoAudioMIME(rawMIME)
		if mimeType == "" {
			return "", fmt.Errorf("unsupported audio MIME type %q; use audio/wav or audio/mp4", rawMIME)
		}
		prefixLen := int64(len("data:")) + int64(len(mimeType)) + int64(len(";base64,"))
		dataURLLen := prefixLen + int64(base64.StdEncoding.EncodedLen(len(audio.Data)))
		if dataURLLen > maxInlineAudioDataURLBytes {
			return "", fmt.Errorf(
				"audio data URL is %d bytes, exceeding the 50 MiB limit",
				dataURLLen,
			)
		}
		return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(audio.Data), nil
	}
	if int64(len(audio.AudioURL)) > maxInlineAudioDataURLBytes {
		return "", fmt.Errorf(
			"audio data URL is %d bytes, exceeding the 50 MiB limit",
			len(audio.AudioURL),
		)
	}
	mediaType, payload, err := parseBase64DataURL(audio.AudioURL)
	if err != nil {
		return "", err
	}
	mimeType := normalizeVideoAudioMIME(mediaType)
	if mimeType == "" {
		return "", fmt.Errorf("unsupported audio MIME type %q; use audio/wav or audio/mp4", mediaType)
	}
	canonicalLen := int64(len("data:")) + int64(len(mimeType)) + int64(len(";base64,")) + int64(len(payload))
	if canonicalLen > maxInlineAudioDataURLBytes {
		return "", fmt.Errorf(
			"audio data URL is %d bytes, exceeding the 50 MiB limit",
			canonicalLen,
		)
	}
	decodedLen, err := validateBase64Payload(payload, maxInlineAudioDataURLBytes)
	if err != nil {
		return "", err
	}
	if decodedLen == 0 {
		return "", errors.New("audio data URL is empty")
	}
	if mediaType == mimeType {
		return audio.AudioURL, nil
	}
	return "data:" + mimeType + ";base64," + payload, nil
}

func normalizeVideoFrameMIME(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	switch mediaType {
	case "image/jpeg", "image/png":
		return mediaType
	}
	return ""
}

func normalizeVideoAudioMIME(value string) string {
	switch normalizeAudioMIME(value) {
	case "audio/wav":
		return "audio/wav"
	case "audio/mp4":
		return "audio/mp4"
	}
	return ""
}

func parseBase64DataURL(raw string) (mediaType, payload string, err error) {
	rest, ok := strings.CutPrefix(raw, "data:")
	if !ok {
		return "", "", errors.New("must be a base64 data URL")
	}
	mediaType, payload, ok = strings.Cut(rest, ";base64,")
	if !ok || mediaType == "" {
		return "", "", errors.New("must be a base64 data URL")
	}
	return mediaType, payload, nil
}

func validateBase64Payload(payload string, maxDecodedBytes int64) (int64, error) {
	if payload == "" {
		return 0, errors.New("data URL base64 payload is empty")
	}
	if strings.ContainsAny(payload, " \t\r\n") {
		return 0, errors.New("data URL base64 payload must not contain whitespace")
	}
	// Check an upper bound before streaming through the decoder so oversized
	// inputs fail immediately.
	if int64(base64.StdEncoding.DecodedLen(len(payload))) > maxDecodedBytes+2 {
		return 0, fmt.Errorf(
			"decoded payload exceeds the %d-byte limit",
			maxDecodedBytes,
		)
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
	if err != nil {
		return 0, fmt.Errorf("invalid base64 data URL payload: %w", err)
	}
	if n > maxDecodedBytes {
		return 0, fmt.Errorf(
			"decoded payload is %d bytes, exceeding the %d-byte limit",
			n,
			maxDecodedBytes,
		)
	}
	return n, nil
}

func isPositiveFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func isNonNegativeFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func isClientVideoCallType(itemType string) bool {
	return itemType == "video_read_call" || itemType == "video_metadata_call"
}

func videoReadExecution(execution string) (string, error) {
	switch execution {
	case "", "server":
		return "server", nil
	case "client":
		return "client", nil
	}
	return "", fmt.Errorf("video read execution %q must be server or client", execution)
}

// encodeVideo encodes a content.KindVideo block as an OpenAI Responses
// input_video_reference content part for either hosted (Files API file_id) or
// client (caller video_id via ClientVideoBlock) execution.
func (wire codec) encodeVideo(v content.Video) (map[string]any, error) {
	s := v.Source
	if s.URI != "" {
		return nil, wire.unsupported(
			"provider-managed video URI; use an OpenAI Files API file ID or ClientVideoBlock",
		)
	}
	if s.URL != "" {
		return nil, wire.unsupported(
			"video URL; use an OpenAI Files API file ID or ClientVideoBlock",
		)
	}
	if s.Data != nil {
		return nil, wire.unsupported(
			"inline video bytes; upload via the OpenAI Files API for server execution or use ClientVideoBlock for client execution",
		)
	}
	if s.ID == "" {
		return nil, wire.unsupported(
			"video requires an OpenAI Files API file ID or ClientVideoBlock",
		)
	}
	if s.Origin == ClientVideoOrigin() {
		return map[string]any{
			"type":      "input_video_reference",
			"execution": "client",
			"video_id":  s.ID,
		}, nil
	}
	return map[string]any{
		"type":      "input_video_reference",
		"execution": "server",
		"file_id":   s.ID,
	}, nil
}

// decodeVideoCall decodes a Responses video_read_call or video_metadata_call
// item. Client-executed calls become ContentToolCall (triggering StopToolUse);
// hosted server-executed calls become ContentProviderToolUse. Both preserve
// the exact raw item (including compression) in Replay for stateless replay.
func (wire codec) decodeVideoCall(
	raw json.RawMessage,
	replay *llm.Opaque,
) ([]llm.Content, error) {
	var v struct {
		ID        string          `json:"id"`
		CallID    string          `json:"call_id"`
		Execution string          `json:"execution"`
		Status    string          `json:"status"`
		Error     json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	name := VideoReadToolName
	if replay.Type == "video_metadata_call" {
		name = VideoMetadataToolName
	}
	switch v.Execution {
	case "client":
		// Only completed calls with a call_id are executable. An in-progress
		// or missing-call-ID item stays partial opaque so an interrupted
		// stream cannot dispatch an unfinished call.
		if v.CallID == "" || (v.Status != "" && v.Status != "completed") {
			replay.Partial = true
			return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
		}
		args, err := extractVideoCallArgs(raw)
		if err != nil {
			return nil, err
		}
		call := tool.Call{
			ID:   v.CallID,
			Name: name,
			Args: args,
		}
		if err := call.Validate(); err != nil {
			return nil, providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"invalid video tool call: %w",
				err,
			)
		}
		return []llm.Content{
			{Kind: llm.ContentToolCall, ToolCall: &call, Replay: replay},
		}, nil
	case "server":
		id := cmp.Or(v.CallID, v.ID)
		if id == "" {
			replay.Partial = true
			return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
		}
		args, err := extractVideoCallArgs(raw)
		if err != nil {
			return nil, err
		}
		status := cmp.Or(v.Status, "completed")
		use := llm.ProviderToolUse{
			ID:      id,
			Name:    name,
			Type:    replay.Type,
			Origin:  wire.origin,
			Status:  status,
			Input:   args,
			IsError: status == "failed" || nonNull(v.Error),
		}
		if err := use.Validate(); err != nil {
			return nil, providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"invalid hosted video tool call: %w",
				err,
			)
		}
		return []llm.Content{
			{Kind: llm.ContentProviderToolUse, ProviderToolUse: &use, Replay: replay},
		}, nil
	case "":
		// OpenAI's response.output_item.added event omits execution while the
		// video call is still in_progress. Keep it opaque (and partial when
		// unfinished) so an interrupted client call is never misclassified as
		// hosted server work.
		if v.Status != "" && v.Status != "completed" {
			replay.Partial = true
		}
		return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
	default:
		return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
	}
}

// decodeVideoCallOutput decodes a hosted video_read_call_output or
// video_metadata_call_output response item as ContentProviderToolResult,
// preserving the complete wire item in Replay for stateless replay.
func (wire codec) decodeVideoCallOutput(
	raw json.RawMessage,
	replay *llm.Opaque,
) ([]llm.Content, error) {
	var v struct {
		ID        string          `json:"id"`
		CallID    string          `json:"call_id"`
		Execution string          `json:"execution"`
		Status    string          `json:"status"`
		Output    json.RawMessage `json:"output"`
		Error     json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if v.Execution != "" && v.Execution != "server" {
		return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
	}
	callID := cmp.Or(v.CallID, v.ID)
	if callID == "" {
		replay.Partial = true
		return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
	}
	result := llm.ProviderToolResult{
		CallID:  callID,
		Type:    replay.Type,
		Origin:  wire.origin,
		IsError: v.Status == "failed" || nonNull(v.Error),
	}
	var diagnostic string
	if len(v.Output) > 0 && json.Unmarshal(v.Output, &diagnostic) == nil && diagnostic != "" {
		result.Output = []content.Block{content.TextBlock(diagnostic)}
	}
	if err := result.Validate(); err != nil {
		return nil, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"invalid hosted video tool output: %w",
			err,
		)
	}
	return []llm.Content{
		{Kind: llm.ContentProviderToolResult, ProviderToolResult: &result, Replay: replay},
	}, nil
}

// extractVideoCallArgs strips the Responses call envelope fields and returns
// the remaining request parameters as canonical JSON without reformatting
// numbers (such as compression).
func extractVideoCallArgs(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, k := range []string{"type", "id", "call_id", "execution", "status"} {
		delete(fields, k)
	}
	return json.Marshal(fields)
}

// encodeVideoToolResult encodes a caller's llm.ToolResult answering a
// client-executed video_metadata_call or video_read_call.
func (wire codec) encodeVideoToolResult(
	callType string,
	res llm.ToolResult,
) (map[string]any, error) {
	texts := make([]string, 0, len(res.Output.Content))
	for _, b := range res.Output.Content {
		if b.Kind != content.KindText || b.Text == nil {
			return nil, wire.unsupported(
				"client %s output requires VideoMetadataOutput.ToolOutput(), VideoReadOutput.ToolOutput(), or diagnostic text",
				callType,
			)
		}
		texts = append(texts, b.Text.Text)
	}
	joined := strings.Join(texts, "\n")
	if res.IsError {
		diag := strings.TrimSpace(joined)
		if diag == "" {
			if callType == "video_metadata_call" {
				diag = "Video metadata unavailable."
			} else {
				diag = "Video read unavailable."
			}
		}
		return wire.videoResultItem(callType, res.CallID, diag), nil
	}
	if len(texts) == 0 {
		return nil, wire.unsupported("client %s output is empty", callType)
	}
	trimmed := strings.TrimSpace(texts[0])
	if len(texts) == 1 && strings.HasPrefix(trimmed, "{") {
		if callType == "video_metadata_call" {
			var meta VideoMetadataOutput
			if err := decodeStrictJSON([]byte(trimmed), &meta); err != nil {
				return nil, wire.unsupported("video metadata output: %v", err)
			}
			if err := meta.Validate(); err != nil {
				return nil, wire.unsupported("%v", err)
			}
			if meta.Error != "" {
				return wire.videoResultItem(callType, res.CallID, meta.Error), nil
			}
			return wire.videoResultItem(callType, res.CallID, map[string]any{
				"duration_seconds": meta.DurationSeconds,
				"width":            meta.Width,
				"height":           meta.Height,
				"source_fps":       meta.SourceFPS,
				"has_audio":        meta.HasAudio,
			}), nil
		}
		var payload VideoReadOutput
		if err := decodeStrictJSON([]byte(trimmed), &payload); err != nil {
			return nil, wire.unsupported("video read output: %v", err)
		}
		wireOut, diag, err := payload.normalize()
		if err != nil {
			return nil, wire.unsupported("%v", err)
		}
		if diag != "" {
			return wire.videoResultItem(callType, res.CallID, diag), nil
		}
		return wire.videoResultItem(callType, res.CallID, wireOut), nil
	}
	if strings.TrimSpace(joined) == "" {
		return nil, wire.unsupported("client %s diagnostic output must be non-empty", callType)
	}
	return wire.videoResultItem(callType, res.CallID, joined), nil
}

func (wire codec) videoResultItem(callType, callID string, output any) map[string]any {
	if callType == "video_metadata_call" {
		return map[string]any{
			"type":      "video_metadata_call_output",
			"execution": "client",
			"call_id":   callID,
			"output":    output,
		}
	}
	return map[string]any{
		"type":      "video_read_call_output",
		"execution": "client",
		"call_id":   callID,
		"status":    "completed",
		"output":    output,
	}
}

func decodeStrictJSON(raw []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON object")
	}
	return nil
}

// countInlineMediaDataURLBytes counts the byte length of all inline image and
// audio data URLs in an encoded Responses input item, including URL prefixes.
func countInlineMediaDataURLBytes(item map[string]any) int64 {
	var total int64
	addDataURL := func(v any) {
		if s, ok := v.(string); ok && strings.HasPrefix(s, "data:") {
			total += int64(len(s))
		}
	}
	switch item["type"] {
	case "video_read_call_output":
		switch out := item["output"].(type) {
		case videoReadWireOutput:
			for _, f := range out.Frames {
				addDataURL(f.ImageURL)
			}
			if out.Audio != nil {
				addDataURL(out.Audio.AudioURL)
			}
		case map[string]any:
			if frames, ok := out["frames"].([]any); ok {
				for _, rawFrame := range frames {
					if frame, ok := rawFrame.(map[string]any); ok {
						addDataURL(frame["image_url"])
					}
				}
			}
			if audio, ok := out["audio"].(map[string]any); ok {
				addDataURL(audio["audio_url"])
			}
		}
	case "message":
		if parts, ok := item["content"].([]any); ok {
			for _, rawPart := range parts {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				switch part["type"] {
				case "input_image":
					addDataURL(part["image_url"])
				case "input_audio":
					addDataURL(part["audio_url"])
				}
			}
		}
	case "function_call_output":
		if parts, ok := item["output"].([]any); ok {
			for _, rawPart := range parts {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				switch part["type"] {
				case "input_image":
					addDataURL(part["image_url"])
				case "input_audio":
					addDataURL(part["audio_url"])
				}
			}
		}
	}
	return total
}
