package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ErrImageGone means the registry has no such image.
var ErrImageGone = errors.New("registry: no such image")

// ErrDeleteUnsupported means the registry does not delete images when asked in
// the standard way. GitHub's has its own API for it, and a self-hosted one has to
// be told to allow it.
var ErrDeleteUnsupported = errors.New("registry: this registry does not support deleting images")

const requestTimeout = 20 * time.Second

// manifestTypes is every form an image's manifest comes in. A registry converts
// to an older form for a client that does not ask for the one it holds, and the
// digest of that is not the image's.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}, ", ")

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// SplitRef takes an image reference apart. ref is a tag or a digest. It reports
// false for one that names no registry, which an image this install built does.
func SplitRef(image string) (host, repo, ref string, ok bool) {
	host, rest, found := strings.Cut(image, "/")
	if !found || !strings.ContainsAny(host, ".:") && host != "localhost" {
		return "", "", "", false
	}
	if name, digest, has := strings.Cut(rest, "@"); has {
		repo, _, _ = strings.Cut(name, ":")
		return host, repo, digest, repo != "" && digest != ""
	}
	repo, ref, found = strings.Cut(rest, ":")
	return host, repo, ref, found && repo != "" && ref != ""
}

// Digest returns what an image is, as opposed to what it is called. Two tags can
// name one image.
func (s *Store) Digest(ctx context.Context, image string) (string, error) {
	r, repo, ref, err := s.remote(ctx, image)
	if err != nil {
		return "", err
	}
	return r.digest(ctx, repo, ref)
}

// DeleteImage removes the image with this digest, under every tag it has. It is
// for the caller to know that none of those is still wanted.
func (s *Store) DeleteImage(ctx context.Context, image, digest string) error {
	r, repo, _, err := s.remote(ctx, image)
	if err != nil {
		return err
	}
	return r.delete(ctx, repo, digest)
}

func (s *Store) remote(ctx context.Context, image string) (r *remote, repo, ref string, err error) {
	host, repo, ref, ok := SplitRef(image)
	if !ok {
		return nil, "", "", fmt.Errorf("registry: %q does not name a registry", image)
	}
	creds, err := s.Credentials(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if host != creds.Host {
		// An image from before the registry was changed. The credential is for
		// the one there is now, and is not for sending to another.
		return nil, "", "", fmt.Errorf("registry: %s is not the registry in use", host)
	}
	return newRemote(creds), repo, ref, nil
}

// remote is a registry as its HTTP API has it.
type remote struct {
	creds Credentials
	http  *http.Client
}

func newRemote(c Credentials) *remote {
	return &remote{creds: c, http: &http.Client{Timeout: requestTimeout}}
}

func (r *remote) digest(ctx context.Context, repo, ref string) (string, error) {
	resp, err := r.do(ctx, http.MethodHead, repo, ref)
	if err != nil {
		return "", err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", ErrImageGone
	default:
		return "", fmt.Errorf("registry: looking up an image answered %d", resp.StatusCode)
	}
	digest := resp.Header.Get("Docker-Content-Digest")
	if !digestRE.MatchString(digest) {
		return "", errors.New("registry: it did not say what the image's digest is")
	}
	return digest, nil
}

func (r *remote) delete(ctx context.Context, repo, digest string) error {
	if !digestRE.MatchString(digest) {
		return fmt.Errorf("registry: %q is not a digest", digest)
	}
	resp, err := r.do(ctx, http.MethodDelete, repo, digest)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusMethodNotAllowed, http.StatusNotFound:
		// Not found as well: the digest has just been read from there, so what
		// was not found is the way to delete it.
		return ErrDeleteUnsupported
	}
	return fmt.Errorf("registry: deleting an image answered %d", resp.StatusCode)
}

func (r *remote) do(ctx context.Context, method, repo, ref string) (*http.Response, error) {
	scheme, host := "https", r.creds.Host
	if r.creds.Insecure {
		scheme = "http"
	}
	if host == "docker.io" {
		host = "registry-1.docker.io" // the name in references is not the server's
	}
	target := scheme + "://" + host + "/v2/" + repo + "/manifests/" + ref

	resp, err := r.send(ctx, method, target, "")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	// It says how it wants to be asked. Which is not known beforehand: one
	// registry takes the password itself, and another sends you to a service
	// that exchanges it for a token.
	auth, err := r.answer(ctx, resp.Header.Get("WWW-Authenticate"))
	if err != nil {
		return nil, err
	}
	resp, err = r.send(ctx, method, target, auth)
	if err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return nil, fmt.Errorf("registry: it refused the credential with %d", resp.StatusCode)
	}
	return resp, err
}

// send returns the response with its body already closed. Nothing here reads one.
func (r *remote) send(ctx context.Context, method, target, auth string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	req.Header.Set("Accept", manifestTypes)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 1<<16)
	return resp, resp.Body.Close()
}

var challengeRE = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

// answer turns a challenge into an Authorization header.
func (r *remote) answer(ctx context.Context, challenge string) (string, error) {
	kind, rest, _ := strings.Cut(challenge, " ")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)
	if err != nil {
		return "", fmt.Errorf("registry: %w", err)
	}
	req.SetBasicAuth(r.creds.Username, r.creds.Password)
	switch strings.ToLower(kind) {
	case "basic":
		return req.Header.Get("Authorization"), nil
	case "bearer":
	default:
		return "", fmt.Errorf("registry: it asks for a kind of sign-in that is not supported: %q", kind)
	}

	params := map[string]string{}
	for _, m := range challengeRE.FindAllStringSubmatch(rest, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" {
		return "", errors.New("registry: it did not say where to sign in")
	}
	if realm.Scheme != "https" && !r.creds.Insecure {
		return "", errors.New("registry: it asks for the password over plain HTTP")
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if params[k] != "" {
			q.Set(k, params[k])
		}
	}
	realm.RawQuery = q.Encode()
	req.URL, req.Host = realm, realm.Host

	resp, err := r.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("registry: sign in: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // read to the end below
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry: signing in answered %d", resp.StatusCode)
	}
	var token struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&token); err != nil {
		return "", errors.New("registry: signing in did not answer with a token")
	}
	if token.Token == "" {
		token.Token = token.AccessToken
	}
	if token.Token == "" {
		return "", errors.New("registry: signing in did not answer with a token")
	}
	return "Bearer " + token.Token, nil
}
