package isolation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// A small registry client: enough to pull a public image's linux/arm64
// layers and config, which is all a krun image starts from.

type imageRef struct {
	registry, repo, tag string
}

// parseRef reads a ref as docker does: docker.io/library/node:22-slim,
// node:22-slim, ghcr.io/x/y:z.
func parseRef(ref string) (imageRef, error) {
	r := imageRef{registry: "registry-1.docker.io", tag: "latest"}
	name := ref
	if i := strings.Index(name, "@"); i >= 0 {
		return r, fmt.Errorf("image %s: refs by digest are not supported", ref)
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, r.tag = name[:i], name[i+1:]
	}
	parts := strings.SplitN(name, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		r.registry, name = parts[0], parts[1]
		if r.registry == "docker.io" {
			r.registry = "registry-1.docker.io"
		}
	}
	if r.registry == "registry-1.docker.io" && !strings.Contains(name, "/") {
		name = "library/" + name
	}
	r.repo = name
	return r, nil
}

type registry struct {
	ref   imageRef
	token string
	http  *http.Client
}

const (
	mtIndex        = "application/vnd.oci.image.index.v1+json"
	mtManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	mtManifest     = "application/vnd.oci.image.manifest.v1+json"
	mtDockerMan    = "application/vnd.docker.distribution.manifest.v2+json"
)

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	} `json:"platform,omitempty"`
}

type manifest struct {
	MediaType string       `json:"mediaType"`
	Manifests []descriptor `json:"manifests"`
	Config    descriptor   `json:"config"`
	Layers    []descriptor `json:"layers"`
}

// pulledImage is an image's layers, gzipped tars in the order they apply,
// and its environment and entrypoint.
type pulledImage struct {
	Layers     []string
	Env        []string
	Entrypoint []string
	Cmd        []string
}

// pull fetches ref's linux/arm64 image, its layers into cache (by digest,
// so a second build fetches none it has).
func pull(ctx context.Context, ref, cache string, progress io.Writer) (pulledImage, error) {
	r, err := parseRef(ref)
	if err != nil {
		return pulledImage{}, err
	}
	reg := &registry{ref: r, http: http.DefaultClient}
	m, err := reg.manifest(ctx, r.tag)
	if err != nil {
		return pulledImage{}, err
	}
	if m.MediaType == mtIndex || m.MediaType == mtManifestList || len(m.Manifests) > 0 {
		var pick string
		for _, d := range m.Manifests {
			if d.Platform != nil && d.Platform.OS == "linux" && d.Platform.Architecture == "arm64" {
				pick = d.Digest
				break
			}
		}
		if pick == "" {
			return pulledImage{}, fmt.Errorf("image %s has no linux/arm64 variant", ref)
		}
		if m, err = reg.manifest(ctx, pick); err != nil {
			return pulledImage{}, err
		}
	}
	var cfg struct {
		Config struct {
			Env        []string `json:"Env"`
			Entrypoint []string `json:"Entrypoint"`
			Cmd        []string `json:"Cmd"`
		} `json:"config"`
	}
	b, err := reg.blobBytes(ctx, m.Config.Digest)
	if err != nil {
		return pulledImage{}, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return pulledImage{}, fmt.Errorf("image %s config: %w", ref, err)
	}
	out := pulledImage{Env: cfg.Config.Env, Entrypoint: cfg.Config.Entrypoint, Cmd: cfg.Config.Cmd}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return out, err
	}
	for i, l := range m.Layers {
		if !strings.Contains(l.MediaType, "gzip") {
			return out, fmt.Errorf("image %s: layer %s is %s; only gzipped layers are supported", ref, l.Digest, l.MediaType)
		}
		p := filepath.Join(cache, strings.ReplaceAll(l.Digest, ":", "-")+".tar.gz")
		if _, err := os.Stat(p); err != nil {
			if progress != nil {
				fmt.Fprintf(progress, "psps: pulling %s layer %d of %d (%d MB)\n", ref, i+1, len(m.Layers), l.Size>>20)
			}
			if err := reg.blobFile(ctx, l.Digest, p); err != nil {
				return out, err
			}
		}
		out.Layers = append(out.Layers, p)
	}
	return out, nil
}

func (reg *registry) get(ctx context.Context, path string, accept []string) (*http.Response, error) {
	u := "https://" + reg.ref.registry + "/v2/" + reg.ref.repo + path
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		for _, a := range accept {
			req.Header.Add("Accept", a)
		}
		if reg.token != "" {
			req.Header.Set("Authorization", "Bearer "+reg.token)
		}
		resp, err := reg.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			ch := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			if err := reg.authenticate(ctx, ch); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			return nil, fmt.Errorf("%s: %s: %s", u, resp.Status, strings.TrimSpace(string(b)))
		}
		return resp, nil
	}
	return nil, errors.New("registry: unauthorized")
}

// authenticate gets an anonymous pull token as the registry's challenge
// says to: Bearer realm="...",service="...",scope="...".
func (reg *registry) authenticate(ctx context.Context, challenge string) error {
	rest, ok := strings.CutPrefix(challenge, "Bearer ")
	if !ok {
		return fmt.Errorf("registry wants %q, which psps cannot give", challenge)
	}
	params := map[string]string{}
	for _, kv := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		params[k] = strings.Trim(v, `"`)
	}
	q := url.Values{}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + reg.ref.repo + ":pull"
	}
	q.Set("scope", scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := reg.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return fmt.Errorf("registry token: %w", err)
	}
	reg.token = t.Token
	if reg.token == "" {
		reg.token = t.AccessToken
	}
	return nil
}

func (reg *registry) manifest(ctx context.Context, ref string) (manifest, error) {
	resp, err := reg.get(ctx, "/manifests/"+ref, []string{mtIndex, mtManifestList, mtManifest, mtDockerMan})
	if err != nil {
		return manifest{}, err
	}
	defer resp.Body.Close()
	var m manifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&m); err != nil {
		return m, fmt.Errorf("manifest %s: %w", ref, err)
	}
	if m.MediaType == "" {
		m.MediaType = resp.Header.Get("Content-Type")
	}
	return m, nil
}

func (reg *registry) blobBytes(ctx context.Context, digest string) ([]byte, error) {
	resp, err := reg.get(ctx, "/blobs/"+digest, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if err := verify(digest, b); err != nil {
		return nil, err
	}
	return b, nil
}

// blobFile downloads a blob to path, checking its digest before it is
// there under that name.
func (reg *registry) blobFile(ctx context.Context, digest, path string) error {
	resp, err := reg.get(ctx, "/blobs/"+digest, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != digest {
		os.Remove(tmp)
		return fmt.Errorf("blob %s arrived as %s", digest, got)
	}
	return os.Rename(tmp, path)
}

func verify(digest string, b []byte) error {
	sum := sha256.Sum256(b)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != digest {
		return fmt.Errorf("blob %s arrived as %s", digest, got)
	}
	return nil
}
