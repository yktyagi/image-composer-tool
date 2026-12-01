package network

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sumHex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestDownloadVerifiedChecksTokenHeadersAndHash(t *testing.T) {
	var gotAuth, gotAccept string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotAccept = r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = w.Write([]byte("deb-bytes"))
	}))
	defer srv.Close()
	ca := pemOf(srv)
	dst := filepath.Join(t.TempDir(), "x.deb")

	err := DownloadVerified(VerifiedDownload{
		URL: srv.URL + "/a/x.deb?ref=1", SHA256: strings.ToUpper(sumHex("deb-bytes")),
		Token: "s3cret", Headers: map[string]string{"Accept": "application/vnd.github.raw"}, CACertPEM: ca,
	}, dst)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer s3cret" || gotAccept != "application/vnd.github.raw" {
		t.Errorf("auth = %q, accept = %q", gotAuth, gotAccept)
	}
	if data, _ := os.ReadFile(dst); string(data) != "deb-bytes" {
		t.Errorf("content = %q", data)
	}
}

func TestDownloadVerifiedRejectsAWrongHashAndRemovesTheFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tampered")) }))
	defer srv.Close()
	dst := filepath.Join(t.TempDir(), "x.deb")
	err := DownloadVerified(VerifiedDownload{URL: srv.URL + "/x.deb?token=abc", SHA256: sumHex("original"), CACertPEM: pemOf(srv)}, dst)
	if err == nil || !strings.Contains(err.Error(), "pinned sha256") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "token=abc") {
		t.Errorf("a query string must not appear in an error: %v", err)
	}
	if _, statErr := os.Stat(dst); !os.IsNotExist(statErr) {
		t.Errorf("the mismatching file must be removed: %v", statErr)
	}
}

func TestDownloadVerifiedFailsOnAnUntrustedCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer srv.Close()
	err := DownloadVerified(VerifiedDownload{URL: srv.URL, SHA256: sumHex("x")}, filepath.Join(t.TempDir(), "x"))
	if err == nil {
		t.Fatal("a server whose CA is not trusted must fail")
	}
}

func TestDownloadVerifiedRejectsHTTPErrorsAndMissingHash(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusNotFound) }))
	defer srv.Close()
	dst := filepath.Join(t.TempDir(), "x")
	if err := DownloadVerified(VerifiedDownload{URL: srv.URL, SHA256: sumHex("x"), CACertPEM: pemOf(srv)}, dst); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want the status", err)
	}
	if err := DownloadVerified(VerifiedDownload{URL: srv.URL}, dst); err == nil {
		t.Error("a download with no sha256 must be refused")
	}
}

func TestDownloadVerifiedRejectsABadCACert(t *testing.T) {
	if err := DownloadVerified(VerifiedDownload{URL: "https://example.invalid/x", SHA256: sumHex("x"), CACertPEM: []byte("not pem")}, filepath.Join(t.TempDir(), "x")); err == nil {
		t.Error("want an error for a CA file with no certificate")
	}
}

// pemOf returns the test server's certificate as PEM.
func pemOf(srv *httptest.Server) []byte {
	cert := srv.Certificate()
	return pemEncode(cert.Raw)
}

func pemEncode(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestDownloadVerifiedRefusesARedirectToPlainHTTP(t *testing.T) {
	plainHits := 0
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits++
		_, _ = w.Write([]byte("body"))
	}))
	defer plain.Close()
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/x", http.StatusFound)
	}))
	defer tlsSrv.Close()
	dst := filepath.Join(t.TempDir(), "x")
	err := DownloadVerified(VerifiedDownload{URL: tlsSrv.URL, SHA256: sumHex("body"), Token: "s3cret", CACertPEM: pemOf(tlsSrv)}, dst)
	if err == nil || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("err = %v, want a refusal of the plain-http redirect", err)
	}
	if plainHits != 0 {
		t.Errorf("the plain-http server was contacted %d time(s); the token would have gone out in clear text", plainHits)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("the token is in the error: %v", err)
	}
}

func TestDownloadVerifiedKeepsCredentialsOnlyForTheOriginalHost(t *testing.T) {
	var gotAuth, gotKey string
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotKey = r.Header.Get("Authorization"), r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte("body"))
	}))
	defer other.Close()
	var sameAuth, sameKey string
	var origin *httptest.Server
	origin = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
		case "/again":
			http.Redirect(w, r, origin.URL+"/final", http.StatusFound)
		default:
			sameAuth, sameKey = r.Header.Get("Authorization"), r.Header.Get("X-Api-Key")
			_, _ = w.Write([]byte("body"))
		}
	}))
	defer origin.Close()
	// Both test servers use the same certificate authority, so one PEM covers them.
	ca := append(pemOf(origin), pemOf(other)...)
	d := VerifiedDownload{SHA256: sumHex("body"), Token: "s3cret", Headers: map[string]string{"X-Api-Key": "k1"}, CACertPEM: ca}

	d.URL = origin.URL + "/away"
	if err := DownloadVerified(d, filepath.Join(t.TempDir(), "a")); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" || gotKey != "" {
		t.Errorf("another host received credentials: Authorization %q, X-Api-Key %q", gotAuth, gotKey)
	}

	d.URL = origin.URL + "/again"
	if err := DownloadVerified(d, filepath.Join(t.TempDir(), "b")); err != nil {
		t.Fatal(err)
	}
	if sameAuth != "Bearer s3cret" || sameKey != "k1" {
		t.Errorf("the original host must keep its credentials across a same-host redirect, got %q and %q", sameAuth, sameKey)
	}
}
