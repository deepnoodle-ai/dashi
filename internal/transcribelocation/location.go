// Package transcribelocation maps a Vertex AI location to the multi-region
// that serves Gemini Transcribe, so the batch and live clients agree.
package transcribelocation

import "strings"

// MultiRegion returns "us" for "global", "us" and us-* regions, and "eu"
// for "eu" and europe-* regions. Gemini Transcribe runs only in those two
// multi-regions; ok is false for any other location.
func MultiRegion(location string) (region string, ok bool) {
	switch {
	case location == "global", location == "us", strings.HasPrefix(location, "us-"):
		return "us", true
	case location == "eu", strings.HasPrefix(location, "europe-"):
		return "eu", true
	}
	return "", false
}
