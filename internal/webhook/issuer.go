package webhook

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// issuerCacheDuration is how long the keys of the issuer are kept before they are fetched again
	// for ID tokens that they don't verify. Issuers publish new keys long before they sign with them
	issuerCacheDuration = time.Minute

	// issuerErrorCacheDuration is how long the webhook waits to reach an issuer that fails again
	issuerErrorCacheDuration = 10 * time.Second

	// maxIssuerResponseBytes is the maximum size of the keys of the issuer
	maxIssuerResponseBytes = 1 << 20 // 1 MiB
)

// issuerTransport fetches the discovery document and the keys of an ID token issuer, at most once
// in a while. go-oidc fetches the keys again for every ID token that they don't verify, as the
// issuer may have new keys, so that anyone could have the webhook flood the issuer with forged
// tokens, or keep it waiting for an issuer that doesn't respond
type issuerTransport struct {
	base http.RoundTripper
	now  func() time.Time

	mu        sync.Mutex
	responses map[string]issuerResponse
}

// issuerResponse is what the issuer responded with, or the error that it couldn't be reached with
type issuerResponse struct {
	status  int
	header  http.Header
	body    []byte
	err     error
	expires time.Time
}

// RoundTrip responds with the last response of the issuer until it expires. The requests that wait
// for the same response are not sent to the issuer either
func (t *issuerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	url := req.URL.String()
	resp, ok := t.responses[url]
	if !ok || !t.now().Before(resp.expires) {
		resp = t.fetch(req)

		duration := issuerCacheDuration
		if resp.err != nil || resp.status != http.StatusOK {
			duration = issuerErrorCacheDuration
		}
		resp.expires = t.now().Add(duration)

		if t.responses == nil {
			t.responses = make(map[string]issuerResponse)
		}
		t.responses[url] = resp
	}

	if resp.err != nil {
		return nil, resp.err
	}

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", resp.status, http.StatusText(resp.status)),
		StatusCode:    resp.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        resp.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(resp.body)),
		ContentLength: int64(len(resp.body)),
		Request:       req,
	}, nil
}

func (t *issuerTransport) fetch(req *http.Request) issuerResponse {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return issuerResponse{err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIssuerResponseBytes))
	if err != nil {
		return issuerResponse{err: err}
	}
	return issuerResponse{status: resp.StatusCode, header: resp.Header, body: body}
}
