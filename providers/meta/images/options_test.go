package images

import (
	"strings"
	"testing"
)

func TestOptionsValidate(t *testing.T) {
	high := 2.5
	for name, options := range map[string]Options{
		"strength":          {ReasoningStrength: "medium"},
		"temperature":       {Temperature: &high},
		"safety_identifier": {SafetyIdentifier: strings.Repeat("a", 65)},
	} {
		if _, err := options.fields(museImage1); err == nil {
			t.Errorf("%s: invalid option accepted", name)
		}
	}
	temp, off := 0.5, false
	for name, options := range map[string]Options{
		"strength":    {ReasoningStrength: "low"},
		"temperature": {Temperature: &temp},
		"tools":       {ToolEnablement: &ToolEnablement{WebSearch: &off}},
	} {
		if _, err := options.fields(museImage2); err == nil {
			t.Errorf("muse-image-2.0 accepted muse-image-1.0 option %s", name)
		}
	}
	fields, err := (Options{SafetyIdentifier: strings.Repeat("x", 64)}).fields(museImage2)
	if err != nil || fields["safety_identifier"] != strings.Repeat("x", 64) {
		t.Fatalf("muse-image-2.0 safety_identifier = %v, %v", fields, err)
	}
}

func TestOptionsCloneDetaches(t *testing.T) {
	temperature, on := 1.0, true
	options := Options{Temperature: &temperature, ToolEnablement: &ToolEnablement{Shell: &on}}
	clone := options.clone()
	temperature, on = 2, false
	if *clone.Temperature != 1 || !*clone.ToolEnablement.Shell {
		t.Fatalf("clone shares state: %+v", clone)
	}
}
