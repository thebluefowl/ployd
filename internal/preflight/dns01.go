// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultCloudflareAPI is Cloudflare's API base.
const DefaultCloudflareAPI = "https://api.cloudflare.com/client/v4"

// CloudflareDNS01 checks the Cloudflare API token cert-manager's ACME DNS-01
// solver uses: the token is valid and active, and it can see the zone of
// every domain the wildcard certificate covers (cert-manager needs Zone:Read
// and DNS:Edit). Skipped when the issuer is not ACME.
type CloudflareDNS01 struct {
	Enabled bool
	// Token is the API token; TokenErr is why it could not be read.
	Token    string
	TokenErr error
	// Domains are the main and preview domains.
	Domains []string
	// APIURL defaults to DefaultCloudflareAPI.
	APIURL string
	HTTP   *http.Client
}

func (*CloudflareDNS01) Name() string  { return "dns01" }
func (*CloudflareDNS01) Title() string { return "DNS-01 credentials" }

type cfResponse struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

func (c *CloudflareDNS01) Run(ctx context.Context) Result {
	if !c.Enabled {
		return skip("the certificate issuer is not ACME DNS-01 (gateway.acme.enabled is off)")
	}
	if c.TokenErr != nil {
		return fail("reading the Cloudflare API token: " + c.TokenErr.Error())
	}
	if strings.TrimSpace(c.Token) == "" {
		return fail("no Cloudflare API token: set gateway.acme.cloudflareApiToken or gateway.acme.existingSecret")
	}
	var verify struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := c.get(ctx, "/user/tokens/verify", &verify); err != nil {
		return fail("verifying the Cloudflare API token: " + err.Error())
	}
	if verify.Status != "active" {
		return fail(fmt.Sprintf("the Cloudflare API token is %q, not active", verify.Status))
	}
	var details []string
	for _, d := range c.Domains {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if d == "" {
			continue
		}
		zone, err := c.zoneOf(ctx, d)
		if err != nil {
			return fail(fmt.Sprintf("finding the Cloudflare zone of %s: %v", d, err))
		}
		if zone == "" {
			return fail(fmt.Sprintf("the token cannot see a Cloudflare zone for %s (it needs Zone:Read and DNS:Edit on that zone)", d))
		}
		details = append(details, fmt.Sprintf("%s is in zone %s", d, zone))
	}
	if len(details) == 0 {
		return warn("token is active, but no main or preview domain is set to check its zone")
	}
	return pass("token is active and sees every zone", details...)
}

// zoneOf finds the zone holding domain: the longest suffix of it that the
// token can read (a.b.example.com tries a.b.example.com, b.example.com,
// example.com).
func (c *CloudflareDNS01) zoneOf(ctx context.Context, domain string) (string, error) {
	labels := strings.Split(domain, ".")
	for i := 0; i < len(labels)-1; i++ {
		name := strings.Join(labels[i:], ".")
		var zones []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if err := c.get(ctx, "/zones?name="+url.QueryEscape(name), &zones); err != nil {
			return "", err
		}
		for _, z := range zones {
			if strings.EqualFold(z.Name, name) {
				return z.Name, nil
			}
		}
	}
	return "", nil
}

func (c *CloudflareDNS01) get(ctx context.Context, path string, out any) error {
	base := c.APIURL
	if base == "" {
		base = DefaultCloudflareAPI
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r cfResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("HTTP %d, unreadable answer", resp.StatusCode)
	}
	if !r.Success || resp.StatusCode/100 != 2 {
		var msgs []string
		for _, e := range r.Errors {
			msgs = append(msgs, fmt.Sprintf("%d %s", e.Code, e.Message))
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.Join(msgs, "; "))
	}
	return json.Unmarshal(r.Result, out)
}
