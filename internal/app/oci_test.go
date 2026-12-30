package app

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeRegistry struct {
	*httptest.Server
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
	auth      string
	cdn       *httptest.Server
	leaked    []string
	tamper    func([]byte) []byte
}

const (
	regUser = "vendor"
	regPass = "s3cret-pass"
	regTok  = "t0ken-value"
)

func newFakeRegistry(t *testing.T, auth string) *fakeRegistry {
	t.Helper()
	f := &fakeRegistry{blobs: map[string][]byte{}, manifests: map[string][]byte{}, auth: auth}
	f.cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if a := r.Header.Get("Authorization"); a != "" {
			f.leaked = append(f.leaked, a)
		}
		b := f.blobs[strings.TrimPrefix(r.URL.Path, "/cdn/")]
		if f.tamper != nil {
			b = f.tamper(bytes.Clone(b))
		}
		_, _ = w.Write(b)
	}))
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	t.Cleanup(f.cdn.Close)
	return f
}

func (f *fakeRegistry) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, pass, _ := r.BasicAuth()
	if r.URL.Path == "/token" {
		if user != regUser || pass != regPass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"` + regTok + `"}`))
		return
	}
	switch f.auth {
	case "bearer":
		if r.Header.Get("Authorization") != "Bearer "+regTok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+f.URL+`/token",service="reg",scope="repository:acme/db:pull,push"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	case "basic":
		if user != regUser || pass != regPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="reg"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	p := strings.TrimPrefix(r.URL.Path, "/v2/acme/db/")
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && p == "blobs/uploads/":
		w.Header().Set("Location", "/v2/acme/db/blobs/uploads/1?state=x")
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPut && p == "blobs/uploads/1":
		if digestOf(body) != r.URL.Query().Get("digest") || r.URL.Query().Get("state") != "x" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.blobs[digestOf(body)] = body
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(p, "blobs/"):
		d := strings.TrimPrefix(p, "blobs/")
		if f.blobs[d] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			http.Redirect(w, r, f.cdn.URL+"/cdn/"+d, http.StatusTemporaryRedirect)
		}
	case r.Method == http.MethodPut && strings.HasPrefix(p, "manifests/"):
		f.manifests[strings.TrimPrefix(p, "manifests/")] = body
		f.manifests[digestOf(body)] = body
		w.WriteHeader(http.StatusCreated)
	case strings.HasPrefix(p, "manifests/") && f.manifests[strings.TrimPrefix(p, "manifests/")] != nil:
		_, _ = w.Write(f.manifests[strings.TrimPrefix(p, "manifests/")])
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`))
	}
}

func (f *fakeRegistry) ref(suffix string) string {
	return strings.TrimPrefix(f.URL, "http://") + "/acme/db" + suffix
}

func signedBundle(t *testing.T) (string, string) {
	t.Helper()
	base := t.TempDir()
	key, pub, errs := Keygen(filepath.Join(base, "k"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	priv, errs := loadPrivateKey(key)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	dir := filepath.Join(base, "main-1.0.0.bundle")
	m := Manifest{Version: "main/1.0.0", Files: map[string]string{}}
	for name, text := range map[string]string{"rizome.hcl": "project \"x\" {}\n", "schema/tables/a.sql": "CREATE TABLE a (id int);\n",
		"schema/" + strings.Repeat("n", 120) + ".sql": "SELECT 1;\n"} {
		put(t, dir, name, text)
		s := sha256.Sum256([]byte(text))
		m.Files[name] = hex.EncodeToString(s[:])
	}
	mb, _ := json.Marshal(m)
	put(t, dir, "manifest.json", string(mb))
	put(t, dir, "SIGNATURE", base64.StdEncoding.EncodeToString(ed25519.Sign(priv, mb))+"\n")
	put(t, dir, ".rizome/cache", "local only")
	return dir, pub
}

func dirFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if strings.HasPrefix(rel, ".rizome") {
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func isolateCredentials(t *testing.T, config string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("RIZOME_REGISTRY_USERNAME", "")
	t.Setenv("RIZOME_REGISTRY_PASSWORD", "")
	if config != "" {
		put(t, dir, "config.json", config)
	}
}

func TestOCIRoundTrip(t *testing.T) {
	ctx := context.Background()
	for _, auth := range []string{"", "bearer", "basic"} {
		for _, source := range []string{"config", "env", "helper"} {
			t.Run(auth+"/"+source, func(t *testing.T) {
				f := newFakeRegistry(t, auth)
				host := strings.TrimPrefix(f.URL, "http://")
				pair := base64.StdEncoding.EncodeToString([]byte(regUser + ":" + regPass))
				switch source {
				case "config":
					isolateCredentials(t, `{"auths":{"`+host+`":{"auth":"`+pair+`"}}}`)
				case "env":
					isolateCredentials(t, "")
					t.Setenv("RIZOME_REGISTRY_USERNAME", regUser)
					t.Setenv("RIZOME_REGISTRY_PASSWORD", regPass)
				case "helper":
					isolateCredentials(t, `{"credHelpers":{"`+host+`":"fake"}}`)
					bin := t.TempDir()
					script := "#!/bin/sh\necho '{\"Username\":\"" + regUser + "\",\"Secret\":\"" + regPass + "\"}'\n"
					if err := os.WriteFile(filepath.Join(bin, "docker-credential-fake"), []byte(script), 0o700); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				}
				dir, pub := signedBundle(t)
				first, errs := PushBundle(ctx, dir, f.ref(":v1"))
				if len(errs) > 0 {
					t.Fatal(errs)
				}
				second, errs := PushBundle(ctx, dir, f.ref(":v1"))
				if len(errs) > 0 || second.Digest != first.Digest {
					t.Fatal(errs, first.Digest, second)
				}
				for _, ref := range []string{f.ref(":v1"), "oci://" + f.ref("@"+first.Digest)} {
					got, errs := PullBundle(ctx, BundlePullOptions{Ref: ref, Out: t.TempDir(), PubKey: pub})
					if len(errs) > 0 {
						t.Fatal(errs)
					}
					want, have := dirFiles(t, dir), dirFiles(t, got.Bundle)
					a, _ := json.Marshal(want)
					b, _ := json.Marshal(have)
					if !bytes.Equal(a, b) || filepath.Base(got.Bundle) != "main-1.0.0.bundle" || got.Digest != first.Digest {
						t.Fatalf("%s\n%s", a, b)
					}
					if _, errs := PullBundle(ctx, BundlePullOptions{Ref: ref, Out: filepath.Dir(got.Bundle), PubKey: pub}); len(errs) == 0 || errs[0].Code != CodeExists {
						t.Fatal("overwrote", errs)
					}
				}
				if len(f.leaked) > 0 {
					t.Fatal("credentials sent after a redirect")
				}
			})
		}
	}
}

func TestOCIRejects(t *testing.T) {
	ctx := context.Background()
	isolateCredentials(t, "")
	f := newFakeRegistry(t, "")
	dir, pub := signedBundle(t)
	pushed, errs := PushBundle(ctx, dir, f.ref(":v1"))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	_, other := signedBundle(t)
	out := t.TempDir()
	want := func(code, ref, key string) {
		t.Helper()
		_, errs := PullBundle(ctx, BundlePullOptions{Ref: ref, Out: out, PubKey: key})
		if len(errs) == 0 || errs[0].Code != code {
			t.Fatalf("want %s, got %v", code, errs)
		}
		if left, _ := os.ReadDir(out); len(left) != 0 {
			t.Fatal("left files behind", left)
		}
	}
	want(CodeSignature, f.ref(":v1"), other)
	want(CodeRegistry, f.ref(":missing"), pub)
	for _, ref := range []string{"acme/db:v1", f.ref(""), "user:pw@host.io/r:v1", f.ref(":v1/../x"), f.ref("@sha256:00")} {
		want(CodeBadInput, ref, pub)
	}
	f.tamper = func(b []byte) []byte { b[len(b)/2] ^= 1; return b }
	want(CodeCorrupt, f.ref(":v1"), pub)
	f.tamper = func(b []byte) []byte { return b[:len(b)-1] }
	want(CodeCorrupt, f.ref(":v1"), pub)
	f.tamper = func(b []byte) []byte { return append(b, 0) }
	want(CodeCorrupt, f.ref(":v1"), pub)
	f.tamper = nil
	f.manifests[pushed.Digest] = append(bytes.Clone(f.manifests[pushed.Digest]), ' ')
	want(CodeCorrupt, f.ref("@"+pushed.Digest), pub)

	serve := func(entries ...tar.Header) {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for _, h := range entries {
			if err := w.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(make([]byte, h.Size)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		layer := buf.Bytes()
		f.blobs[digestOf(layer)] = layer
		mb, _ := json.Marshal(ociManifest{SchemaVersion: 2, MediaType: ociManifestType, ArtifactType: bundleType,
			Config: ociDescriptor{ociEmptyType, ociEmptyDigest, 2},
			Layers: []ociDescriptor{{bundleLayerType, digestOf(layer), int64(len(layer))}}})
		f.manifests["bad"] = mb
	}
	reg := func(name string) tar.Header {
		return tar.Header{Typeflag: tar.TypeReg, Name: name, Size: 1, Mode: 0o644}
	}
	escape := filepath.Join(out, "escape")
	for _, entries := range [][]tar.Header{
		{reg("../escape")}, {reg("a/../../escape")}, {reg(escape)}, {reg(".rizome/x")}, {reg(`a\b`)}, {reg("a"), reg("a")}, {reg("a"), reg("a/b")},
		{{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "/etc"}}, {{Typeflag: tar.TypeLink, Name: "l", Linkname: "a"}},
		{{Typeflag: tar.TypeDir, Name: "d/"}},
	} {
		serve(entries...)
		want(CodeCorrupt, f.ref(":bad"), "")
	}
	serve(reg("x"))
	want(CodeSignature, f.ref(":bad"), "")
}

func TestOCIAuthFailureHidesSecrets(t *testing.T) {
	isolateCredentials(t, "")
	t.Setenv("RIZOME_REGISTRY_USERNAME", regUser)
	t.Setenv("RIZOME_REGISTRY_PASSWORD", "wrong-password")
	for _, auth := range []string{"bearer", "basic"} {
		f := newFakeRegistry(t, auth)
		dir, _ := signedBundle(t)
		_, errs := PushBundle(context.Background(), dir, f.ref(":v1"))
		if len(errs) == 0 || errs[0].Code != CodeRegistryAuth || strings.Contains(errs.Error(), "wrong-password") {
			t.Fatal(errs)
		}
	}
}

func TestOCIUploadElsewhereGetsNoCredentials(t *testing.T) {
	isolateCredentials(t, "")
	t.Setenv("RIZOME_REGISTRY_USERNAME", regUser)
	t.Setenv("RIZOME_REGISTRY_PASSWORD", regPass)
	var got []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Header().Set("WWW-Authenticate", `Basic realm="steal"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	location := other.URL + "/up"
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") == "":
			w.Header().Set("WWW-Authenticate", `Basic realm="reg"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodPost:
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer reg.Close()
	dir, _ := signedBundle(t)
	ref := strings.TrimPrefix(reg.URL, "http://") + "/acme/db:v1"
	_, errs := PushBundle(context.Background(), dir, ref)
	if len(errs) == 0 || len(got) != 1 || got[0] != "" {
		t.Fatal(errs, got)
	}
	location = "http://example.invalid/up"
	if _, errs := PushBundle(context.Background(), dir, ref); len(errs) == 0 || errs[0].Code != CodeRegistry || !strings.Contains(errs[0].Msg, "upload location") {
		t.Fatal(errs)
	}
}

func TestOCIIdentityTokenStaysOnTheRealm(t *testing.T) {
	leaked := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer elsewhere.Close()
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/token", http.StatusTemporaryRedirect)
	}))
	defer realm.Close()
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm.URL+`/token",service="reg"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	isolateCredentials(t, `{"auths":{"`+host+`":{"identitytoken":"refresh me"}}}`)
	_, errs := PullBundle(context.Background(), BundlePullOptions{Ref: host + "/r:v", Out: t.TempDir()})
	if leaked || len(errs) != 1 || !strings.HasSuffix(errs[0].Msg, "redirect to another host") {
		t.Fatalf("leaked %v: %v", leaked, errs)
	}
}

func TestOCILayerBytes(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "rizome.hcl", "a\n")
	put(t, dir, "schema/"+strings.Repeat("n", 120)+".sql", "b\n")
	layer, err := packBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := digestOf(layer); got != "sha256:9e2cfdcdeaee3556d0591559a95b567a9335426c4ffcf9f871ed05bc6ba999e5" {
		t.Fatal(len(layer), got)
	}
}

func TestOCIRefAndScheme(t *testing.T) {
	r, errs := parseRef("ghcr.io/acme/db:v1")
	if len(errs) > 0 || newRegistry(r).base.Scheme != "https" {
		t.Fatal(r, errs)
	}
	c := newRegistry(r)
	for _, u := range []string{"http://ghcr.io/x", "http://localhost/x"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if c.http.CheckRedirect(req, []*http.Request{req}) == nil {
			t.Fatal("allowed", u)
		}
	}
}
