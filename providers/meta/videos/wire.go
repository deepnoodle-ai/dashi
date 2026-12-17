package videos

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/media"
)

const (
	minDuration         = 4 * time.Second
	maxDuration         = 30 * time.Second
	maxReferenceImages  = 20
	maxReferenceVideos  = 5
	maxPreparedBytes    = 32 << 20
	maxInlineMediaBytes = 16 << 20
)

var supportedAspectRatios = []string{"16:9", "9:16", "4:3", "3:4", "1:1", "21:9"}

func encodeVideo(
	input media.VideoInput,
	options Options,
	files content.Origin,
	ownsVideo func(content.Origin) bool,
) ([]byte, error) {
	if err := options.validate(); err != nil {
		return nil, err
	}
	if input.FirstFrame != nil || input.LastFrame != nil {
		return nil, errors.New("videos: Muse Video 2 uses reference_images rather than first or last frames")
	}
	s := input.Settings
	if s.Size != (media.Size{}) {
		return nil, errors.New("videos: exact video size is not supported; use aspect ratio and resolution")
	}
	if s.DisableAudio {
		return nil, errors.New("videos: Muse Video 2 always generates synchronized audio")
	}
	if s.Resolution != "" && s.Resolution != "720p" {
		return nil, fmt.Errorf("videos: unsupported video resolution %q", s.Resolution)
	}
	if s.AspectRatio != "" && !slices.Contains(supportedAspectRatios, s.AspectRatio) {
		return nil, fmt.Errorf("videos: unsupported video aspect ratio %q", s.AspectRatio)
	}
	if s.Duration > 0 {
		if s.Duration < minDuration || s.Duration > maxDuration || s.Duration%time.Second != 0 {
			return nil, errors.New("videos: video duration must be whole seconds from 4 to 30")
		}
	}
	prompt, err := encodePrompt(input.Prompt)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":  input.Model,
		"prompt": prompt,
	}
	if s.Duration > 0 {
		body["duration"] = int(s.Duration / time.Second)
	}
	if s.AspectRatio != "" {
		body["ratio"] = s.AspectRatio
	}
	if s.Resolution != "" {
		body["resolution"] = s.Resolution
	}
	if options.SafetyIdentifier != "" {
		body["safety_identifier"] = options.SafetyIdentifier
	}
	if len(input.ReferenceImages) > maxReferenceImages {
		return nil, fmt.Errorf("videos: at most %d reference images are supported", maxReferenceImages)
	}
	if len(input.ReferenceImages) > 0 {
		refs := make([]map[string]string, 0, len(input.ReferenceImages))
		for _, block := range input.ReferenceImages {
			if block.Kind != content.KindImage || block.Image == nil {
				return nil, errors.New("videos: reference image must be an image block")
			}
			if block.Image.Detail != "" {
				return nil, errors.New("videos: reference images do not accept image detail")
			}
			ref, err := imageReference(block.Image.Source, files)
			if err != nil {
				return nil, err
			}
			refs = append(refs, ref)
		}
		body["reference_images"] = refs
	}
	refVideos := make([]content.Block, 0, len(input.ReferenceVideos)+1)
	switch input.Operation {
	case "", media.VideoGenerate:
		if input.SourceVideo != nil {
			return nil, errors.New("videos: source video requires edit or extend operation")
		}
		refVideos = append(refVideos, input.ReferenceVideos...)
	case media.VideoEdit:
		if input.SourceVideo == nil {
			return nil, errors.New("videos: edit requires a source video")
		}
		refVideos = append(refVideos, *input.SourceVideo)
		refVideos = append(refVideos, input.ReferenceVideos...)
	case media.VideoExtend:
		if input.SourceVideo == nil {
			return nil, errors.New("videos: extend requires a source video")
		}
		prev, err := videoReference(*input.SourceVideo, files, ownsVideo)
		if err != nil {
			return nil, fmt.Errorf("videos: previous video: %w", err)
		}
		body["previous_video"] = prev
		refVideos = append(refVideos, input.ReferenceVideos...)
	default:
		return nil, fmt.Errorf("videos: unsupported video operation %q", input.Operation)
	}
	if len(refVideos) > maxReferenceVideos {
		return nil, fmt.Errorf("videos: at most %d reference videos are supported", maxReferenceVideos)
	}
	if len(refVideos) > 0 {
		refs := make([]map[string]string, 0, len(refVideos))
		for _, block := range refVideos {
			ref, err := videoReference(block, files, ownsVideo)
			if err != nil {
				return nil, fmt.Errorf("videos: reference video: %w", err)
			}
			refs = append(refs, ref)
		}
		body["reference_videos"] = refs
	}
	if len(options.ReferenceAudios) > 0 {
		refs := make([]map[string]string, 0, len(options.ReferenceAudios))
		for _, block := range options.ReferenceAudios {
			ref, err := audioReference(block, files)
			if err != nil {
				return nil, fmt.Errorf("videos: reference audio: %w", err)
			}
			refs = append(refs, ref)
		}
		body["reference_audios"] = refs
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPreparedBytes {
		return nil, errors.New("videos: prepared request body exceeds 32 MiB")
	}
	return raw, nil
}

func encodePrompt(blocks []content.Block) (string, error) {
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Kind != content.KindText || block.Text == nil ||
			len(block.Text.Citations) > 0 {
			return "", errors.New("videos: prompt requires plain text blocks")
		}
		parts = append(parts, block.Text.Text)
	}
	prompt := strings.Join(parts, "\n")
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("videos: prompt requires non-empty text")
	}
	return prompt, nil
}

func imageReference(source content.Source, files content.Origin) (map[string]string, error) {
	source = source.WithDetectedMIMEType("")
	switch {
	case source.Data != nil:
		if source.MIMEType != "image/png" && source.MIMEType != "image/jpeg" &&
			source.MIMEType != "image/webp" {
			return nil, fmt.Errorf("videos: unsupported image MIME type %q", source.MIMEType)
		}
		if len(source.Data) > maxInlineMediaBytes {
			return nil, errors.New("videos: inline image exceeds 16 MiB")
		}
		return map[string]string{"image_url": source.DataURL()}, nil
	case source.URL != "":
		if err := validateHTTPURL(source.URL, source.ExpiresAt); err != nil {
			return nil, err
		}
		return map[string]string{"image_url": source.URL}, nil
	case source.ID != "":
		if source.Origin != files {
			return nil, errors.New("videos: file ID belongs to another Files API destination")
		}
		return map[string]string{"file_id": source.ID}, nil
	}
	return nil, errors.New("videos: image reference requires bytes, HTTP URL, or Meta file ID")
}

func videoReference(
	block content.Block,
	files content.Origin,
	ownsVideo func(content.Origin) bool,
) (map[string]string, error) {
	if block.Kind != content.KindVideo || block.Video == nil || block.Validate() != nil {
		return nil, errors.New("video reference requires a valid video block")
	}
	source := block.Video.Source.WithDetectedMIMEType("")
	switch {
	case source.ID != "":
		if ownsVideo != nil && ownsVideo(source.Origin) {
			return map[string]string{"video_id": source.ID}, nil
		}
		if source.Origin == files {
			return map[string]string{"file_id": source.ID}, nil
		}
		return nil, errors.New("video ID belongs to another destination")
	case source.URL != "":
		if err := validateHTTPURL(source.URL, source.ExpiresAt); err != nil {
			return nil, err
		}
		return map[string]string{"video_url": source.URL}, nil
	case source.Data != nil:
		if source.MIMEType != "video/mp4" && source.MIMEType != "video/quicktime" {
			return nil, fmt.Errorf("unsupported video MIME type %q", source.MIMEType)
		}
		if len(source.Data) > maxInlineMediaBytes {
			return nil, errors.New("inline video exceeds 16 MiB")
		}
		return map[string]string{"video_url": source.DataURL()}, nil
	}
	return nil, errors.New("video reference requires bytes, HTTP URL, Meta file ID, or video ID")
}

func audioReference(block content.Block, files content.Origin) (map[string]string, error) {
	if block.Kind != content.KindAudio || block.Audio == nil || block.Validate() != nil {
		return nil, errors.New("audio reference requires a valid audio block")
	}
	source := block.Audio.Source.WithDetectedMIMEType("")
	switch {
	case source.ID != "":
		if source.Origin != files {
			return nil, errors.New("file ID belongs to another Files API destination")
		}
		return map[string]string{"file_id": source.ID}, nil
	case source.URL != "":
		if err := validateHTTPURL(source.URL, source.ExpiresAt); err != nil {
			return nil, err
		}
		return map[string]string{"audio_url": source.URL}, nil
	case source.Data != nil:
		if source.MIMEType == "" {
			return nil, errors.New("inline audio requires a MIME type")
		}
		if base64.StdEncoding.EncodedLen(len(source.Data))+
			len("data:"+source.MIMEType+";base64,") > maxPreparedBytes {
			return nil, errors.New("inline audio exceeds request bound")
		}
		return map[string]string{"audio_url": source.DataURL()}, nil
	}
	return nil, errors.New("audio reference requires bytes, HTTP URL, or Meta file ID")
}

func validateHTTPURL(raw string, expiresAt *time.Time) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.User != nil {
		return errors.New("videos: reference URL must be HTTP(S) without user info")
	}
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return errors.New("videos: reference URL has expired")
	}
	return nil
}

type jobWireResponse struct {
	ID     string          `json:"id"`
	Model  string          `json:"model"`
	Status string          `json:"status"`
	Error  json.RawMessage `json:"error"`
}

func decodeJobWire(raw []byte) (jobWireResponse, error) {
	var wire jobWireResponse
	if err := json.Unmarshal(raw, &wire); err != nil {
		return jobWireResponse{}, err
	}
	return wire, nil
}

func (w jobWireResponse) failureMessage() string {
	raw := strings.TrimSpace(string(w.Error))
	if raw == "" || raw == "null" {
		return ""
	}
	var message string
	if json.Unmarshal(w.Error, &message) == nil {
		return message
	}
	var object struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(w.Error, &object) == nil {
		if object.Message != "" {
			return object.Message
		}
		if object.Code != "" {
			return object.Code
		}
	}
	return raw
}
