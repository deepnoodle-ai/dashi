package videos

import (
	"errors"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/content"
)

const (
	maxReferenceAudios       = 5
	maxSafetyIdentifierRunes = 64
)

// Options holds controls specific to Meta's Videos API that do not belong to
// Dashi's provider-independent VideoInput.
type Options struct {
	// ReferenceAudios supplies up to five voice or music clips referenced as
	// @Audio1..@Audio5 in the prompt. Each block must be an audio block with
	// an HTTP(S) URL, inline audio bytes, or a Meta Files API ID.
	ReferenceAudios []content.Block `json:"reference_audios,omitempty"`
	// SafetyIdentifier is a stable end-user ID Meta uses for abuse detection,
	// up to 64 characters.
	SafetyIdentifier string `json:"safety_identifier,omitempty"`
}

func (o Options) hasValues() bool {
	return len(o.ReferenceAudios) > 0 || o.SafetyIdentifier != ""
}

func (o Options) clone() Options {
	if len(o.ReferenceAudios) > 0 {
		audios := make([]content.Block, len(o.ReferenceAudios))
		for i, block := range o.ReferenceAudios {
			audios[i] = block.Clone()
		}
		o.ReferenceAudios = audios
	}
	return o
}

func (o Options) validate() error {
	if len(o.ReferenceAudios) > maxReferenceAudios {
		return errors.New("videos: at most five reference audio clips are supported")
	}
	if o.SafetyIdentifier != "" &&
		utf8.RuneCountInString(o.SafetyIdentifier) > maxSafetyIdentifierRunes {
		return errors.New("videos: safety identifier exceeds 64 characters")
	}
	return nil
}
