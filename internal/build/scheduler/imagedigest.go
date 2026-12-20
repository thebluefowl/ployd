// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

// manifestAccept lists the manifest media types a registry may answer a
// tag with (an index for a multi-arch image).
const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// ResolveDigest asks the image's registry for the digest a tag points at,
// anonymously (public images only: the registry's bearer-token challenge is
// answered without credentials). It is Config.ResolveImage's default.
func ResolveDigest(ctx context.Context, r plan.ImageRef) (string, error) {
	return resolveDigest(ctx, &http.Client{Timeout: 20 * time.Second}, r)
}

func resolveDigest(ctx context.Context, c *http.Client, r plan.ImageRef) (string, error) {
	host := r.Host
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	path := r.Path
	if host == "registry-1.docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	u := "https://" + host + "/v2/" + path + "/manifests/" + r.Tag
	token := ""
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", manifestAccept)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := c.Do(req)
		if err != nil {
			return "", fmt.Errorf("resolving %s: %w", r.Repo()+":"+r.Tag, err)
		}
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK:
			d := resp.Header.Get("Docker-Content-Digest")
			if !digestRE.MatchString(d) {
				return "", fmt.Errorf("%s answered without a manifest digest", host)
			}
			return d, nil
		case resp.StatusCode == http.StatusUnauthorized && token == "":
			if token, err = bearerToken(ctx, c, resp.Header.Get("Www-Authenticate")); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("resolving %s: %s answered %s (is the image public?)", r.Repo()+":"+r.Tag, host, resp.Status)
		}
	}
	return "", fmt.Errorf("resolving %s: %s refused the anonymous token", r.Repo()+":"+r.Tag, host)
}

// bearerToken answers a `Bearer realm="...",service="...",scope="..."`
// challenge with an anonymous token.
func bearerToken(ctx context.Context, c *http.Client, challenge string) (string, error) {
	rest, ok := strings.CutPrefix(challenge, "Bearer ")
	if !ok {
		return "", fmt.Errorf("the registry wants %q authentication: only public images can be resolved", challenge)
	}
	params := map[string]string{}
	for _, kv := range strings.Split(rest, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok {
			params[k] = strings.Trim(v, `"`)
		}
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != "https" {
		return "", fmt.Errorf("the registry's token realm %q is not an https URL", params["realm"])
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if params[k] != "" {
			q.Set(k, params[k])
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t) != nil {
		return "", fmt.Errorf("the registry refused an anonymous token (%s): only public images can be resolved", resp.Status)
	}
	return cmp.Or(t.Token, t.AccessToken), nil
}
