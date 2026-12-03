package toolname

import "testing"

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"crm":           "crm",
		"Billing tools": "Billing_tools",
		"crm.v2":        "crm_v2",
		"a-b_C9":        "a-b_C9",
		"café":          "caf_",
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Cut("abcdef", 3); got != "abc" {
		t.Errorf("Cut = %q", got)
	}
}
