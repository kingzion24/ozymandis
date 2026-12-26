package registry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func remoteAt(t *testing.T, h http.HandlerFunc) *remote {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return newRemote(Credentials{
		Host: strings.TrimPrefix(srv.URL, "http://"), Username: "u", Password: "p", Insecure: true,
	})
}

func TestReferencesAreTakenApart(t *testing.T) {
	for image, want := range map[string]string{
		"reg.example.com/apps/a-web:d1":           "reg.example.com apps/a-web d1",
		"10.0.0.1:5000/a-web:d1":                  "10.0.0.1:5000 a-web d1",
		"localhost/a:b":                           "localhost a b",
		"reg.example.com/a@" + testDigest:         "reg.example.com a " + testDigest,
		"reg.example.com/a:tag@" + testDigest:     "reg.example.com a " + testDigest,
		"nginx:alpine":                            "",
		"library/nginx:alpine":                    "",
		"reg.example.com/no-tag":                  "",
		"ozymandis.invalid/not-built-yet:pending": "ozymandis.invalid not-built-yet pending",
	} {
		host, repo, ref, ok := SplitRef(image)
		if got := strings.TrimSpace(host + " " + repo + " " + ref); ok != (want != "") || ok && got != want {
			t.Errorf("%s: %q %t, want %q", image, got, ok, want)
		}
	}
}

// A registry that takes the password itself.
func TestARegistryWithAPassword(t *testing.T) {
	var deleted string
	r := remoteAt(t, func(w http.ResponseWriter, req *http.Request) {
		if u, p, _ := req.BasicAuth(); u != "u" || p != "p" {
			w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case req.Method == http.MethodHead && req.URL.Path == "/v2/apps/web/manifests/d1":
			if !strings.Contains(req.Header.Get("Accept"), "oci.image.index") {
				t.Error("asked for the image without saying in which forms, so its digest would be another one's")
			}
			w.Header().Set("Docker-Content-Digest", testDigest)
		case req.Method == http.MethodDelete:
			deleted = req.URL.Path
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	d, err := r.digest(ctx, "apps/web", "d1")
	if err != nil || d != testDigest {
		t.Fatalf("digest = %q, %v", d, err)
	}
	if err := r.delete(ctx, "apps/web", d); err != nil || deleted != "/v2/apps/web/manifests/"+testDigest {
		t.Errorf("deleted %q, %v", deleted, err)
	}
	if _, err := r.digest(ctx, "apps/web", "d2"); !errors.Is(err, ErrImageGone) {
		t.Errorf("err = %v, want it gone", err)
	}
	// A tag here would remove the tag alone, or nothing, depending on whose it is.
	if err := r.delete(ctx, "apps/web", "d1"); err == nil {
		t.Error("a delete by tag was sent")
	}
}

// A registry that sends you somewhere else for a token first.
func TestARegistryWithATokenService(t *testing.T) {
	var r *remote
	r = remoteAt(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			if u, p, _ := req.BasicAuth(); u != "u" || p != "p" {
				t.Error("no password for the token")
			}
			if s := req.URL.Query().Get("scope"); s != "repository:web:pull,delete" || req.URL.Query().Get("service") != "reg" {
				t.Errorf("asked for %s", req.URL.RawQuery)
			}
			w.Write([]byte(`{"access_token":"abc"}`)) //nolint:errcheck
			return
		}
		if req.Header.Get("Authorization") != "Bearer abc" {
			w.Header().Set("WWW-Authenticate",
				`Bearer realm="http://`+r.creds.Host+`/token",service="reg",scope="repository:web:pull,delete"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	if err := r.delete(context.Background(), "web", testDigest); err != nil {
		t.Error(err)
	}
}

func TestARegistryThatWillNot(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotFound} {
		r := remoteAt(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if err := r.delete(ctx, "web", testDigest); !errors.Is(err, ErrDeleteUnsupported) {
			t.Errorf("%d: %v, want it said that deleting is not supported", status, err)
		}
	}
	// The rest are failures, and not an answer about the image.
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError, http.StatusTooManyRequests} {
		r := remoteAt(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if _, err := r.digest(ctx, "web", "d1"); err == nil || errors.Is(err, ErrImageGone) {
			t.Errorf("%d: %v, want a failure that is not \"gone\"", status, err)
		}
		if err := r.delete(ctx, "web", testDigest); err == nil || errors.Is(err, ErrDeleteUnsupported) {
			t.Errorf("%d: %v, want a failure", status, err)
		}
	}
	// It may not have the password sent in the clear to wherever it likes.
	r := remoteAt(t, func(w http.ResponseWriter, _ *http.Request) {})
	r.creds.Insecure = false
	if _, err := r.answer(ctx, `Bearer realm="http://elsewhere.example.test/token"`); err == nil || !strings.Contains(err.Error(), "plain HTTP") {
		t.Errorf("err = %v, want a refusal", err)
	}
}
