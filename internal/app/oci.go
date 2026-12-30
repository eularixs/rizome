package app

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eularixs/rizome/internal/core/model"
	"github.com/eularixs/rizome/internal/core/version"
)

// Codes for OCI registries.
const (
	CodeRegistry     = "REGISTRY_FAILED"
	CodeRegistryAuth = "REGISTRY_AUTH"
	CodeCorrupt      = "BUNDLE_CORRUPT"
)

const (
	ociManifestType = "application/vnd.oci.image.manifest.v1+json"
	ociEmptyType    = "application/vnd.oci.empty.v1+json"
	ociEmptyDigest  = "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"
	bundleType      = "application/vnd.rizome.bundle.v1"
	bundleLayerType = "application/vnd.rizome.bundle.layer.v1.tar"
	bundleVersionAt = "dev.rizome.bundle.version"

	maxManifest = 1 << 20
	maxLayer    = 64 << 20
)

var (
	ociRepo   = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	ociTag    = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	ociDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	ociHost   = regexp.MustCompile(`^([a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(:[0-9]+)?$`)
	ociCode   = regexp.MustCompile(`^[A-Z_]{1,40}$`)
	authParam = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)
)

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ociManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	ArtifactType  string            `json:"artifactType"`
	Config        ociDescriptor     `json:"config"`
	Layers        []ociDescriptor   `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type ociRef struct {
	host, repo, tag, digest string
}

func (r ociRef) target() string {
	if r.digest != "" {
		return r.digest
	}
	return r.tag
}

func parseRef(s string) (ociRef, model.Errors) {
	bad := Fail(CodeBadInput, "invalid OCI reference", "use <host>/<repository>:<tag> or <host>/<repository>@sha256:<digest>")
	s = strings.TrimPrefix(s, "oci://")
	var r ociRef
	s, r.digest, _ = strings.Cut(s, "@")
	host, repo, ok := strings.Cut(s, "/")
	if !ok || !ociHost.MatchString(host) || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		return r, bad
	}
	repo, tag, tagged := strings.Cut(repo, ":")
	r.host, r.repo, r.tag = host, repo, tag
	if !ociRepo.MatchString(repo) || (tagged && !ociTag.MatchString(tag)) || (r.digest != "" && !ociDigest.MatchString(r.digest)) || r.target() == "" {
		return r, bad
	}
	return r, nil
}

// BundlePushResult reports a pushed bundle.
type BundlePushResult struct {
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
	Version   string `json:"version"`
}

// PushBundle publishes a bundle directory to an OCI registry (BD-5).
func PushBundle(ctx context.Context, dir, ref string) (*BundlePushResult, model.Errors) {
	r, errs := parseRef(ref)
	if len(errs) > 0 {
		return nil, errs
	}
	m, errs := VerifyBundle(dir, "")
	if len(errs) > 0 {
		return nil, errs
	}
	layer, err := packBundle(dir)
	if err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	if len(layer) > maxLayer {
		return nil, Fail(CodeFiles, "the bundle is larger than 64 MiB", "")
	}
	config := []byte("{}")
	om := ociManifest{SchemaVersion: 2, MediaType: ociManifestType, ArtifactType: bundleType,
		Config:      ociDescriptor{ociEmptyType, ociEmptyDigest, int64(len(config))},
		Layers:      []ociDescriptor{{bundleLayerType, digestOf(layer), int64(len(layer))}},
		Annotations: map[string]string{bundleVersionAt: m.Version}}
	mb, _ := json.Marshal(om)
	digest := digestOf(mb)
	if r.digest != "" && r.digest != digest {
		return nil, Fail(CodeBadInput, "the bundle has digest "+digest+", not the digest in the reference", "push to a tag")
	}
	c := newRegistry(r)
	for _, b := range [][]byte{config, layer} {
		if errs := c.upload(ctx, b); len(errs) > 0 {
			return nil, errs
		}
	}
	res, errs := c.do(ctx, http.MethodPut, c.url("manifests/"+r.target()), ociManifestType, mb)
	if len(errs) > 0 {
		return nil, errs
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return nil, c.status(res, "put the manifest")
	}
	return &BundlePushResult{Reference: r.host + "/" + r.repo + "@" + digest, Digest: digest, Version: m.Version}, nil
}

// BundlePullOptions configure rizome bundle pull.
type BundlePullOptions struct {
	Ref    string
	Out    string
	PubKey string
}

// BundlePullResult reports a pulled bundle.
type BundlePullResult struct {
	Bundle  string `json:"bundle"`
	Digest  string `json:"digest"`
	Version string `json:"version"`
}

// PullBundle fetches a bundle from an OCI registry into Out, verifying the
// digests and, unless PubKey is empty, the signature (BD-5).
func PullBundle(ctx context.Context, o BundlePullOptions) (*BundlePullResult, model.Errors) {
	r, errs := parseRef(o.Ref)
	if len(errs) > 0 {
		return nil, errs
	}
	c := newRegistry(r)
	mb, errs := c.get(ctx, "manifests/"+r.target(), maxManifest)
	if len(errs) > 0 {
		return nil, errs
	}
	digest := digestOf(mb)
	if r.digest != "" && r.digest != digest {
		return nil, corrupt("the manifest does not match its digest")
	}
	var om ociManifest
	if err := json.Unmarshal(mb, &om); err != nil || om.SchemaVersion != 2 || om.MediaType != ociManifestType || om.ArtifactType != bundleType ||
		len(om.Layers) != 1 || om.Layers[0].MediaType != bundleLayerType || om.Config != (ociDescriptor{ociEmptyType, ociEmptyDigest, 2}) {
		return nil, corrupt("the manifest is not a rizome bundle")
	}
	l := om.Layers[0]
	if !ociDigest.MatchString(l.Digest) || l.Size <= 0 || l.Size > maxLayer {
		return nil, corrupt("the layer descriptor has a bad digest or size (limit 64 MiB)")
	}
	layer, errs := c.get(ctx, "blobs/"+l.Digest, l.Size)
	if len(errs) > 0 {
		return nil, errs
	}
	if int64(len(layer)) != l.Size || digestOf(layer) != l.Digest {
		return nil, corrupt("the layer does not match its digest and size")
	}
	if err := os.MkdirAll(o.Out, 0o755); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	tmp, err := os.MkdirTemp(o.Out, ".pull-*")
	if err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := unpackBundle(layer, tmp); err != nil {
		return nil, corrupt("bad bundle archive: " + err.Error())
	}
	m, errs := VerifyBundle(tmp, o.PubKey)
	if len(errs) > 0 {
		return nil, errs
	}
	if _, _, ok := version.Split(m.Version); !ok || strings.Contains(m.Version, `\`) {
		return nil, corrupt("manifest.json has a bad version")
	}
	dir := filepath.Join(o.Out, strings.ReplaceAll(m.Version, "/", "-")+".bundle")
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		return nil, Fail(CodeExists, dir+" exists", "remove it or pass another --out")
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, Fail(CodeFiles, err.Error(), "")
	}
	return &BundlePullResult{Bundle: dir, Digest: digest, Version: m.Version}, nil
}

func corrupt(msg string) model.Errors {
	return Fail(CodeCorrupt, msg, "do not install this bundle; push it again from a good copy")
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func packBundle(dir string) ([]byte, error) {
	var names []string
	err := filepath.WalkDir(dir, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, fp)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == ".rizome" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New(rel + " is not a regular file")
		}
		names = append(names, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(n)))
		if err != nil {
			return nil, err
		}
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: n, Mode: 0o644, Size: int64(len(b)), Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := w.Write(b); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackBundle(layer []byte, dir string) error {
	r := tar.NewReader(bytes.NewReader(layer))
	var total int64
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		first, _, _ := strings.Cut(h.Name, "/")
		if h.Typeflag != tar.TypeReg || !fs.ValidPath(h.Name) || h.Name == "." || strings.ContainsAny(h.Name, "\\:") || strings.EqualFold(first, ".rizome") {
			return errors.New("unsafe entry " + strconv.Quote(h.Name))
		}
		if total += h.Size; h.Size < 0 || total > maxLayer {
			return errors.New("the files are larger than 64 MiB")
		}
		fp := filepath.Join(dir, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(fp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, r)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
}

type registry struct {
	ref   ociRef
	base  *url.URL
	local bool
	auth  string
	http  *http.Client
}

const formType = "application/x-www-form-urlencoded"

func newRegistry(r ociRef) *registry {
	host := r.host
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	c := &registry{ref: r, base: &url.URL{Scheme: "https", Host: host}}
	if isLocalhost(c.base.Hostname()) {
		c.base.Scheme, c.local = "http", true
	}
	c.http = &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if !c.secure(req.URL) {
			return errors.New("redirect to a URL without HTTPS")
		}
		if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
			if req.Method == http.MethodPost && via[0].Header.Get("Content-Type") == formType {
				return errors.New("redirect to another host")
			}
		}
		return nil
	}}
	return c
}

func isLocalhost(h string) bool {
	ip := net.ParseIP(h)
	return h == "localhost" || (ip != nil && ip.IsLoopback())
}

func (c *registry) secure(u *url.URL) bool {
	return u.Scheme == "https" || (c.local && u.Scheme == "http" && isLocalhost(u.Hostname()))
}

func (c *registry) url(p string) *url.URL {
	return c.base.JoinPath("v2", c.ref.repo, p)
}

func (c *registry) send(ctx context.Context, method string, u *url.URL, contentType, auth string, body []byte) (*http.Response, model.Errors) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, Fail(CodeRegistry, "invalid URL from the registry "+c.ref.host, "")
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if method == http.MethodGet && strings.Contains(u.Path, "/manifests/") {
		req.Header.Set("Accept", ociManifestType)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, Fail(CodeRegistry, method+" "+u.Host+": "+err.Error(), "check the reference and the network")
	}
	return res, nil
}

// do sends to the registry or an upload location, answering one auth
// challenge. Credentials only go to the registry host and its token realm.
func (c *registry) do(ctx context.Context, method string, u *url.URL, contentType string, body []byte) (*http.Response, model.Errors) {
	own := u.Scheme == c.base.Scheme && u.Host == c.base.Host
	auth := ""
	if own {
		auth = c.auth
	}
	res, errs := c.send(ctx, method, u, contentType, auth, body)
	if len(errs) > 0 || res.StatusCode != http.StatusUnauthorized || !own || res.Request.URL.Host != c.base.Host {
		return res, errs
	}
	_ = res.Body.Close()
	if errs := c.login(ctx, res.Header.Get("WWW-Authenticate")); len(errs) > 0 {
		return nil, errs
	}
	return c.send(ctx, method, u, contentType, c.auth, body)
}

func (c *registry) login(ctx context.Context, challenge string) model.Errors {
	denied := Fail(CodeRegistryAuth, c.ref.host+" refused the request: authentication failed", loginFix)
	scheme, rest, _ := strings.Cut(challenge, " ")
	cred := credentials(ctx, c.ref.host)
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(cred.user+":"+cred.secret))
	if strings.EqualFold(scheme, "basic") {
		if cred.user == "" {
			return denied
		}
		c.auth = basic
		return nil
	}
	params := map[string]string{}
	for _, p := range authParam.FindAllStringSubmatch(rest, -1) {
		params[strings.ToLower(p[1])] = p[2]
	}
	u, err := url.Parse(params["realm"])
	if !strings.EqualFold(scheme, "bearer") || err != nil || !c.secure(u) {
		return denied
	}
	q := u.Query()
	for _, k := range []string{"service", "scope"} {
		if params[k] != "" {
			q.Set(k, params[k])
		}
	}
	method, contentType, auth, body := http.MethodGet, "", "", []byte(nil)
	if cred.refresh != "" {
		q.Set("grant_type", "refresh_token")
		q.Set("refresh_token", cred.refresh)
		q.Set("client_id", "rizome")
		method, contentType, body = http.MethodPost, formType, []byte(q.Encode())
	} else {
		u.RawQuery = q.Encode()
		if cred.user != "" {
			auth = basic
		}
	}
	res, errs := c.send(ctx, method, u, contentType, auth, body)
	if len(errs) > 0 {
		return errs
	}
	defer func() { _ = res.Body.Close() }()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, maxManifest)).Decode(&t) != nil || t.Token+t.AccessToken == "" {
		return denied
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	c.auth = "Bearer " + t.Token
	return nil
}

const loginFix = "docker login <registry>, or set RIZOME_REGISTRY_USERNAME and RIZOME_REGISTRY_PASSWORD"

func (c *registry) status(res *http.Response, what string) model.Errors {
	msg := c.ref.host + ": could not " + what + " (HTTP " + strconv.Itoa(res.StatusCode) + ")"
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return Fail(CodeRegistryAuth, msg, loginFix)
	}
	return Fail(CodeRegistry, msg, "check the reference and the registry")
}

func (c *registry) get(ctx context.Context, p string, limit int64) ([]byte, model.Errors) {
	res, errs := c.do(ctx, http.MethodGet, c.url(p), "", nil)
	if len(errs) > 0 {
		return nil, errs
	}
	defer func() { _ = res.Body.Close() }()
	what, _, _ := strings.Cut(p, "/")
	what = "get the " + strings.TrimSuffix(what, "s")
	if res.StatusCode != http.StatusOK {
		var e struct {
			Errors []struct {
				Code string `json:"code"`
			} `json:"errors"`
		}
		errs := c.status(res, what)
		if json.NewDecoder(io.LimitReader(res.Body, maxManifest)).Decode(&e) == nil && len(e.Errors) > 0 && ociCode.MatchString(e.Errors[0].Code) {
			errs[0].Msg += " " + e.Errors[0].Code
		}
		return nil, errs
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, Fail(CodeRegistry, c.ref.host+": could not "+what+": "+err.Error(), "try again")
	}
	if int64(len(b)) > limit {
		return nil, corrupt("the registry sent more bytes than expected")
	}
	return b, nil
}

func (c *registry) upload(ctx context.Context, blob []byte) model.Errors {
	digest := digestOf(blob)
	res, errs := c.do(ctx, http.MethodHead, c.url("blobs/"+digest), "", nil)
	if len(errs) > 0 {
		return errs
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return nil
	}
	start := c.url("blobs/uploads")
	start.Path += "/"
	res, errs = c.do(ctx, http.MethodPost, start, "", nil)
	if len(errs) > 0 {
		return errs
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return c.status(res, "start an upload")
	}
	loc, err := res.Location()
	if err != nil || !c.secure(loc) {
		return Fail(CodeRegistry, c.ref.host+": the upload location is missing or not HTTPS", "check the registry")
	}
	q := loc.Query()
	q.Set("digest", digest)
	loc.RawQuery = q.Encode()
	res, errs = c.do(ctx, http.MethodPut, loc, "application/octet-stream", blob)
	if len(errs) > 0 {
		return errs
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return c.status(res, "upload a blob")
	}
	return nil
}

type credential struct {
	user, secret, refresh string
}

func credentials(ctx context.Context, host string) credential {
	if u, p := os.Getenv("RIZOME_REGISTRY_USERNAME"), os.Getenv("RIZOME_REGISTRY_PASSWORD"); u != "" && p != "" {
		return credential{user: u, secret: p}
	}
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return credential{}
		}
		dir = filepath.Join(home, ".docker")
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return credential{}
	}
	var cfg struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
		CredsStore  string            `json:"credsStore"`
		CredHelpers map[string]string `json:"credHelpers"`
	}
	if json.Unmarshal(b, &cfg) != nil {
		return credential{}
	}
	server := host
	if host == "docker.io" {
		host, server = "index.docker.io", "https://index.docker.io/v1/"
	}
	helper := cfg.CredHelpers[host]
	if helper == "" {
		helper = cfg.CredsStore
	}
	if helper != "" && !strings.ContainsAny(helper, `/\`) {
		cmd := exec.CommandContext(ctx, "docker-credential-"+helper, "get")
		cmd.Stdin = strings.NewReader(server)
		var h struct{ Username, Secret string }
		if out, err := cmd.Output(); err == nil && json.Unmarshal(out, &h) == nil && h.Secret != "" {
			if h.Username == "<token>" {
				return credential{refresh: h.Secret}
			}
			return credential{user: h.Username, secret: h.Secret}
		}
	}
	for key, a := range cfg.Auths {
		k := key
		if _, after, ok := strings.Cut(k, "://"); ok {
			k = after
		}
		if k, _, _ = strings.Cut(k, "/"); k != host {
			continue
		}
		if a.IdentityToken != "" {
			return credential{refresh: a.IdentityToken}
		}
		raw, err := base64.StdEncoding.DecodeString(a.Auth)
		if user, secret, ok := strings.Cut(string(raw), ":"); err == nil && ok {
			return credential{user: user, secret: secret}
		}
	}
	return credential{}
}
