package gemini

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/media"
	"github.com/deepnoodle-ai/dashi/model"
)

func (p *MediaClient) imageEvidence(
	in media.ImageInput,
) (*media.ModelInfo, []string, error) {
	info, known := p.ImageModelInfo(in.Model)
	if !known {
		unverified, err := (media.ImageCapabilities{}).Check(
			in,
			p.config.CapabilityPolicy,
		)
		return nil, unverified, err
	}
	unverified, err := info.Image.Check(in, p.config.CapabilityPolicy)
	return &info, unverified, err
}

// PrepareImage encodes a single native image call without network I/O.
func (p *MediaClient) PrepareImage(
	ctx context.Context,
	in media.ImageInput,
) (media.ImageRequest, error) {
	if err := ctx.Err(); err != nil {
		return media.ImageRequest{}, err
	}
	if err := in.Validate(); err != nil {
		return media.ImageRequest{}, p.failure(media.ErrorInvalidRequest, "%w", err)
	}
	if strings.HasPrefix(in.Model, "imagen-") {
		return media.ImageRequest{}, p.failure(
			media.ErrorUnsupported,
			imagenShutDown,
		)
	}
	if in.Mask != nil ||
		in.Settings.Size.Width != 0 ||
		in.Settings.Quality != "" ||
		in.Settings.OutputMIMEType != "" || in.Settings.Count > 1 {
		return media.ImageRequest{}, p.failure(
			media.ErrorUnsupported,
			"Gemini image mask, exact size, quality, output MIME, or count above one",
		)
	}
	if err := validateImageModelResolution(
		in.Model,
		in.Settings.Resolution,
	); err != nil {
		return media.ImageRequest{}, p.failure(media.ErrorUnsupported, "%w", err)
	}
	if err := validateImageModelAspectRatio(
		in.Model,
		in.Settings.AspectRatio,
	); err != nil {
		return media.ImageRequest{}, p.failure(media.ErrorUnsupported, "%w", err)
	}
	if in.Operation == media.ImageGenerate && len(in.ReferenceImages) > 0 {
		return media.ImageRequest{}, p.failure(
			media.ErrorInvalidRequest,
			"reference images require edit operation",
		)
	}
	info, unverified, err := p.imageEvidence(in)
	if err != nil {
		return media.ImageRequest{}, p.failure(media.ErrorUnsupported, "%w", err)
	}
	parts := make([]any, 0, len(in.Prompt)+len(in.ReferenceImages))
	for _, b := range in.Prompt {
		var part any
		var err error
		if b.Kind == content.KindVideo {
			part, err = p.imageVideoPart(in.Model, b)
		} else {
			part, err = p.imagePart(b)
		}
		if err != nil {
			return media.ImageRequest{}, err
		}
		parts = append(parts, part)
	}
	for _, b := range in.ReferenceImages {
		part, err := p.imagePart(b)
		if err != nil {
			return media.ImageRequest{}, err
		}
		parts = append(parts, part)
	}
	config := map[string]any{"responseModalities": []string{"IMAGE"}}
	if in.Settings.AspectRatio != "" || in.Settings.Resolution != "" {
		imageConfig := map[string]any{}
		if in.Settings.AspectRatio != "" {
			imageConfig["aspectRatio"] = in.Settings.AspectRatio
		}
		if in.Settings.Resolution != "" {
			imageConfig["imageSize"] = in.Settings.Resolution
		}
		config["imageConfig"] = imageConfig
	}
	body, err := json.Marshal(map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": parts}},
		"generationConfig": config,
	})
	if err != nil {
		return media.ImageRequest{}, err
	}
	return media.NewImageRequest(media.ImageRequestSnapshot{
		Origin:           p.imageOrigin(in.Model),
		Input:            in,
		Effective:        in.Settings,
		Body:             body,
		ContentType:      "application/json",
		ModelInfo:        info,
		CapabilityPolicy: p.config.CapabilityPolicy,
		Unverified:       unverified,
	})
}

func (p *MediaClient) imagePart(b content.Block) (any, error) {
	switch b.Kind {
	case content.KindText:
		if len(b.Text.Citations) > 0 {
			return nil, p.failure(media.ErrorUnsupported, "image prompt citations")
		}
		return map[string]any{"text": b.Text.Text}, nil
	case content.KindImage:
		if b.Image.Detail != "" {
			return nil, p.failure(media.ErrorUnsupported, "image detail")
		}
		return p.inlineImage(b.Image.Source)
	default:
		return nil, p.failure(
			media.ErrorUnsupported,
			"image prompt block %q",
			b.Kind,
		)
	}
}

// imageVideoPart encodes a video prompt block as fileData, the shape the
// model path uses for file URIs.
func (p *MediaClient) imageVideoPart(name string, b content.Block) (any, error) {
	if err := checkImageVideo(name, b); err != nil {
		return nil, p.failure(media.ErrorUnsupported, "%w", err)
	}
	source := b.Video.Source
	if source.URI != "" && !p.ownsSource(source) {
		return nil, p.failure(
			media.ErrorUnsupported,
			"Gemini video URI belongs to another destination",
		)
	}
	file := map[string]any{"fileUri": cmp.Or(source.URI, source.URL)}
	if source.MIMEType != "" {
		file["mimeType"] = source.MIMEType
	}
	return map[string]any{"fileData": file}, nil
}

// videoToImageModel reports the image models that take a video prompt
// (https://aistudio.google.com/docs/image-generation, "Video-to-image
// generation", read 2026-12-08).
func videoToImageModel(name string) bool {
	switch name {
	case "gemini-nano-banana-3", "gemini-nano-banana-2.1",
		"gemini-3.1-flash-image", "gemini-3.1-flash-lite-image":
		return true
	}
	return false
}

// checkImageVideo applies Google's video-to-image rules: a supported model,
// and a video that is a Files API URI or a public YouTube URL. Dashi never
// fetches either.
func checkImageVideo(name string, b content.Block) error {
	if !videoToImageModel(name) {
		return fmt.Errorf(
			"%s does not take video input; use gemini-nano-banana-3, gemini-nano-banana-2.1, gemini-3.1-flash-image, or gemini-3.1-flash-lite-image",
			name,
		)
	}
	source := b.Video.Source
	if source.URI == "" && !youTubeURL(source.URL) {
		return errors.New("image video input requires a Files API URI or a public YouTube URL")
	}
	return nil
}

func youTubeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "youtube.com", "www.youtube.com", "m.youtube.com", "youtu.be":
		return true
	}
	return false
}

func (p *MediaClient) inlineImage(source content.Source) (any, error) {
	source = source.WithDetectedMIMEType("")
	if source.Data == nil || !strings.HasPrefix(source.MIMEType, "image/") {
		return nil, p.failure(
			media.ErrorUnsupported,
			"Gemini media references require inline image bytes",
		)
	}
	return map[string]any{
		"inlineData": map[string]any{
			"mimeType": source.MIMEType,
			"data":     base64.StdEncoding.EncodeToString(source.Data),
		},
	}, nil
}

// SendImage dispatches the prepared image call exactly once.
func (p *MediaClient) SendImage(
	ctx context.Context,
	prepared media.ImageRequest,
) (media.Result, error) {
	in := prepared.Input()
	if prepared.Origin() != p.imageOrigin(in.Model) ||
		prepared.ContentType() != "application/json" {
		return media.Result{}, p.failure(
			media.ErrorInvalidRequest,
			"prepared image request belongs to another destination",
		)
	}
	raw, err := p.do(
		ctx,
		http.MethodPost,
		p.imageURL(in.Model),
		prepared.Body(),
		prepared.ContentType(),
		maxImageResponseBytes,
		false,
	)
	if err != nil {
		return media.Result{}, err
	}
	var response struct {
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		ResponseID    string          `json:"responseId"`
		ModelVersion  string          `json:"modelVersion"`
		UsageMetadata json.RawMessage `json:"usageMetadata"`
		Candidates    []struct {
			FinishReason  string `json:"finishReason"`
			FinishMessage string `json:"finishMessage"`
			Content       struct {
				Parts []struct {
					Text       string `json:"text"`
					Thought    bool   `json:"thought"`
					InlineData *struct {
						MIMEType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return media.Result{}, p.failure(
			media.ErrorProtocol,
			"decode image response: %w",
			err,
		)
	}
	result := media.Result{
		Kind:       media.KindImage,
		Requested:  model.ModelRef{Provider: p.Provider(), Model: in.Model},
		API:        ImageAPI,
		ResponseID: response.ResponseID,
		RawUsage:   media.ReportedUsage(response.UsageMetadata),
	}
	if response.ModelVersion != "" {
		result.Served = model.ModelRef{
			Provider: p.Provider(),
			Model:    response.ModelVersion,
		}
	}
	reason, message := "", ""
	for _, candidate := range response.Candidates {
		if reason == "" && candidate.FinishReason != "STOP" {
			reason, message = candidate.FinishReason, candidate.FinishMessage
		}
		for _, part := range candidate.Content.Parts {
			if part.Thought {
				continue
			}
			if part.Text != "" {
				result.Content = append(result.Content, content.TextBlock(part.Text))
			}
			if part.InlineData != nil {
				if !strings.HasPrefix(part.InlineData.MIMEType, "image/") {
					return result, p.failure(
						media.ErrorProtocol,
						"non-image data in image response",
					)
				}
				data, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
				if err != nil {
					return result, p.failure(
						media.ErrorProtocol,
						"decode generated image: %w",
						err,
					)
				}
				result.Content = append(
					result.Content,
					content.ImageBlock(content.Source{
						Data:     data,
						MIMEType: part.InlineData.MIMEType,
					}),
				)
			}
		}
	}
	if blocked := response.PromptFeedback.BlockReason; blocked != "" &&
		len(response.Candidates) == 0 {
		return result, p.failure(
			media.ErrorProtocol,
			"no image in Gemini response (prompt blocked: %s)",
			blocked,
		)
	}
	if err := noImageError(result, reason, message); err != nil {
		return result, p.failure(media.ErrorProtocol, "%w", err)
	}
	if err := result.Validate(); err != nil {
		return result, p.failure(media.ErrorProtocol, "%w", err)
	}
	return result, nil
}

// imagenShutDown is the error text for an imagen- model. Google shut Imagen
// down on the Gemini API on 2026-08-17 and, since 2026-12-08, names Nano
// Banana 3 as the replacement (https://aistudio.google.com/docs/deprecations).
const imagenShutDown = "Imagen was shut down on the Gemini API on 2026-08-17; " +
	"use gemini-nano-banana-3"

// noImageError explains an image response that holds no image. Gemini
// declines some prompts, for example with finish reason IMAGE_RECITATION or
// IMAGE_SAFETY, and the reason tells the caller what to change. reason is
// empty when the response gave none. It returns nil when there is an image.
func noImageError(result media.Result, reason, message string) error {
	for _, block := range result.Content {
		if block.Kind == content.KindImage {
			return nil
		}
	}
	switch {
	case reason == "":
		return errors.New("no image in Gemini response")
	case message == "":
		return fmt.Errorf("no image in Gemini response (finish reason %s)", reason)
	default:
		return fmt.Errorf(
			"no image in Gemini response (finish reason %s): %s",
			reason,
			message,
		)
	}
}
