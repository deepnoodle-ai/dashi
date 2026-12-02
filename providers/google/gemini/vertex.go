package gemini

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"sync"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
)

// vertexScope is the OAuth scope Vertex AI documents for its API. It has no
// narrower scope.
const vertexScope = "https://www.googleapis.com/auth/cloud-platform"

// vertexHost returns the Vertex AI host for location. The hosts follow the
// Google GenAI SDK: global has no regional prefix, and the multi-regions us
// and eu use regional endpoints.
func vertexHost(location string) string {
	switch location {
	case "global":
		return "aiplatform.googleapis.com"
	case "us", "eu":
		return "aiplatform." + location + ".rep.googleapis.com"
	default:
		return location + "-aiplatform.googleapis.com"
	}
}

// isVertexHost reports whether host is one of the forms vertexHost returns,
// so Dashi's own ADC token goes to Vertex AI and no other Google service.
// A host with a port is refused.
func isVertexHost(host string) bool {
	switch host {
	case "aiplatform.googleapis.com",
		"aiplatform.us.rep.googleapis.com",
		"aiplatform.eu.rep.googleapis.com":
		return true
	}
	location, ok := strings.CutSuffix(host, "-aiplatform.googleapis.com")
	return ok && location != "" && !strings.ContainsFunc(location, func(c rune) bool {
		return c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9')
	})
}

// vertexCredentials finds Application Default Credentials with the Vertex
// scope, as the GenAI SDK's UseDefaultCredentials does.
func vertexCredentials() (*auth.Credentials, error) {
	return credentials.DetectDefault(&credentials.DetectOptions{
		Scopes: []string{vertexScope},
	})
}

// vertexAuth sends Application Default Credentials on raw HTTP calls to
// Vertex AI. It detects ADC on first use and keeps it; a failed detection is
// not kept, so the next send tries again. auth.Credentials caches and
// refreshes the token. The zero value is not usable; set detect.
type vertexAuth struct {
	detect func() (*auth.Credentials, error)

	mu          sync.Mutex
	credentials *auth.Credentials
}

func newVertexAuth() *vertexAuth {
	return &vertexAuth{detect: vertexCredentials}
}

// vertexAuthError says which credential step failed, so callers can report
// it as an authentication failure in their own error type.
type vertexAuthError struct {
	step string
	err  error
}

func (e *vertexAuthError) Error() string { return e.step + ": " + e.err.Error() }
func (e *vertexAuthError) Unwrap() error { return e.err }

// header returns the Authorization header and, for user credentials, the
// quota project as X-Goog-User-Project, which Vertex needs to bill the call.
func (a *vertexAuth) header(ctx context.Context) (http.Header, error) {
	a.mu.Lock()
	creds := a.credentials
	if creds == nil {
		var err error
		creds, err = a.detect()
		if err != nil {
			a.mu.Unlock()
			return nil, &vertexAuthError{"find Application Default Credentials", err}
		}
		a.credentials = creds
	}
	a.mu.Unlock()
	token, err := creds.Token(ctx)
	if err != nil {
		return nil, &vertexAuthError{"get access token", err}
	}
	header := http.Header{}
	header.Set("Authorization", cmp.Or(token.Type, "Bearer")+" "+token.Value)
	quota, err := creds.QuotaProjectID(ctx)
	if err != nil {
		return nil, &vertexAuthError{"get quota project", err}
	}
	if quota != "" {
		header.Set("X-Goog-User-Project", quota)
	}
	return header, nil
}
