package network

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// VerifiedDownload describes one download whose content is pinned by a SHA-256.
type VerifiedDownload struct {
	URL    string
	SHA256 string // hex, either case
	// Token is sent as "Authorization: Bearer <Token>", with the custom headers, only
	// to the host the download started at: a redirect to another host drops them, and
	// a redirect to a URL that is not https is refused.
	Token   string
	Headers map[string]string
	// CACertPEM is one more certificate authority to trust besides the system's.
	CACertPEM []byte
}

// DownloadVerified fetches d.URL into dstPath and fails, removing the file, when
// the content does not have the pinned SHA-256. The token and headers are never
// part of an error message.
func DownloadVerified(d VerifiedDownload, dstPath string) error {
	want := strings.ToLower(strings.TrimSpace(d.SHA256))
	if want == "" {
		return fmt.Errorf("download of %s has no sha256 to check it against", redactedURL(d.URL))
	}
	client, err := verifiedClient(d.CACertPEM)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, d.URL, nil)
	if err != nil {
		return fmt.Errorf("download request for %s: %w", redactedURL(d.URL), err)
	}
	for k, v := range d.Headers {
		req.Header.Set(k, v)
	}
	if d.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.Token)
	}
	client.CheckRedirect = redirectPolicy(req.URL.Host, d)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download of %s failed: %w", redactedURL(d.URL), urlErrorWithoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download of %s: unexpected HTTP status %d", redactedURL(d.URL), resp.StatusCode)
	}
	return writeChecked(resp.Body, dstPath, want, redactedURL(d.URL))
}

// maxRedirects matches net/http's default.
const maxRedirects = 10

// redirectPolicy follows a redirect only over https, and sends the token and the
// custom headers only to the host (and port) the download started at. net/http alone
// would keep them across an https-to-http redirect on the same host, and would carry
// custom headers to any other host.
func redirectPolicy(origHost string, d VerifiedDownload) func(*http.Request, []*http.Request) error {
	return func(next *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		if next.URL.Scheme != "https" {
			return fmt.Errorf("redirected to a URL that is not https")
		}
		if next.URL.Host != origHost {
			next.Header.Del("Authorization")
			for k := range d.Headers {
				next.Header.Del(k)
			}
		}
		return nil
	}
}

// writeChecked copies r to dstPath and removes it when its SHA-256 is not want.
func writeChecked(r io.Reader, dstPath, want, label string) error {
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dstPath, err)
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, h), r)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dstPath)
		if copyErr != nil {
			return fmt.Errorf("write %s: %w", dstPath, copyErr)
		}
		return fmt.Errorf("write %s: %w", dstPath, closeErr)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		_ = os.Remove(dstPath)
		return fmt.Errorf("%s does not match its pinned sha256: expected %s, got %s", label, want, got)
	}
	return nil
}

// verifiedClient is the secure client, trusting the system's authorities plus
// caPEM when given.
func verifiedClient(caPEM []byte) (*http.Client, error) {
	client := NewSecureHTTPClient()
	if len(caPEM) == 0 {
		return client, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("the caCert file holds no PEM certificate")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		return nil, fmt.Errorf("cannot add a certificate authority to the HTTP client")
	}
	cfg := transport.TLSClientConfig.Clone()
	cfg.RootCAs = pool
	cfg.MinVersion = tls.VersionTLS12
	transport.TLSClientConfig = cfg
	return client, nil
}

// redactedURL drops the query and any credentials from a URL for messages: a
// query string can carry a token.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparsable URL)"
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return u.String()
}

// urlErrorWithoutURL unwraps a *url.Error, whose text repeats the full URL.
func urlErrorWithoutURL(err error) error {
	if ue, ok := err.(*url.Error); ok {
		return ue.Err
	}
	return err
}

// NewVerifiedDownload builds a VerifiedDownload from a template's settings: the
// bearer token is read from the environment variable tokenEnv (when given) and the
// private CA from the PEM file caCertPath. It fails when the variable is unset,
// rather than sending an unauthenticated request that a private server answers
// with a misleading 404.
func NewVerifiedDownload(rawURL, sha256hex, tokenEnv string, headers map[string]string, caCertPath string) (VerifiedDownload, error) {
	spec := VerifiedDownload{URL: rawURL, SHA256: sha256hex, Headers: headers}
	if tokenEnv != "" {
		spec.Token = os.Getenv(tokenEnv)
		if strings.TrimSpace(spec.Token) == "" {
			return spec, fmt.Errorf("download of %s needs a token, but the environment variable %s is not set "+
				"(with sudo, run it as: sudo -E)", hostAndPath(rawURL), tokenEnv)
		}
	}
	if caCertPath != "" {
		pem, err := os.ReadFile(caCertPath)
		if err != nil {
			return spec, fmt.Errorf("read the caCert of %s: %w", hostAndPath(rawURL), err)
		}
		spec.CACertPEM = pem
	}
	return spec, nil
}

func hostAndPath(raw string) string {
	raw = strings.TrimPrefix(raw, "https://")
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	return raw
}
