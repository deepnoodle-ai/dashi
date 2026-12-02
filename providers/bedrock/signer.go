package bedrock

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// signingService is the SigV4 service name the endpoint accepts.
const signingService = "bedrock"

// signer is an http.RoundTripper that signs each request with SigV4.
type signer struct {
	next        http.RoundTripper
	credentials aws.CredentialsProvider
	region      string
	// unsigned sends a request without a signature when credentials cannot
	// be retrieved, for routes that may authenticate requests themselves.
	unsigned bool
}

func (s *signer) RoundTrip(req *http.Request) (*http.Response, error) {
	next := s.next
	if next == nil {
		next = http.DefaultTransport
	}
	ctx := req.Context()
	credentials, err := s.credentials.Retrieve(ctx)
	if err != nil {
		if s.unsigned {
			return next.RoundTrip(req)
		}
		closeBody(req)
		return nil, err
	}
	var body []byte
	if req.Body != nil {
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	// A RoundTripper must not modify the caller's request.
	signed := req.Clone(ctx)
	signed.Body = io.NopCloser(bytes.NewReader(body))
	signed.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	signed.ContentLength = int64(len(body))
	signed.Header.Del("Authorization")
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	signed.Header.Set("X-Amz-Content-Sha256", hash)
	err = v4.NewSigner().SignHTTP(
		ctx,
		credentials,
		signed,
		hash,
		signingService,
		s.region,
		time.Now(),
	)
	if err != nil {
		return nil, err
	}
	return next.RoundTrip(signed)
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		req.Body.Close()
	}
}
