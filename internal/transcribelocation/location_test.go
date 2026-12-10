package transcribelocation

import "testing"

func TestMultiRegion(t *testing.T) {
	for location, want := range map[string]string{
		"global": "us", "us": "us", "us-central1": "us", "us-east4": "us",
		"eu": "eu", "europe-west4": "eu",
		"asia-northeast1": "", "": "", "usa": "",
	} {
		got, ok := MultiRegion(location)
		if got != want || ok != (want != "") {
			t.Errorf("MultiRegion(%q) = %q, %v; want %q", location, got, ok, want)
		}
	}
}
